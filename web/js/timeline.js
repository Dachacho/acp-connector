/* ramen web UI — timeline module. Native ES module, zero build step. */
import { PROVIDER_ORDER, dom, el, formatClock, isNearBottom, modelLabel, persistedSubCards, providerLabel, scrollToBottom, state, toast, runtime, svgIcon } from './state.js';
import { refreshDiffBadge } from './drawers.js';
import { api } from './api.js';
import { isFinalToolStatus } from './live.js';
import { copyText, markdownBlockEnd, renderMarkdown, renderMarkdownInto, splitMarkdownText } from './markdown.js';
import { renderQuickReplies } from './questions.js';
import { fetchThreadDetail, loadThreadDetail } from './main.js';
import { parseToolSummaryLine, shortenToolDetail, formatToolLabel, describeTool, toolBucketForName, summarizeTools, createToolIcon, syncToolRun, appendToolToGroup, renderPersistedToolGroup } from './tools.js';
import { renderSubagentBar, createSubagentCard, parseSubagentPayload, registerPersistedSubagent, handleSubagentUpdate } from './subagents.js';

const TRAILING_BLANK_RE = /(?:\n[ \t]*)+$/;
const TOOL_FAIL_STATUS_RE = /fail|error|denied|reject/;
const TOOL_CANCEL_STATUS_RE = /cancel|interrupt|abort/;
const RUN_DURATION_TICK_MS = 1000;

/* Server-sent wake that hands finished subagent results back to the parent
   (internal/httpapi/wake.go). It is a user-role message to the agent, but the
   user did not type it, so it renders as a collapsed notice. */
export const WAKE_PREFIX = '[subagent results]';

export function isWakeMessage(content) {
  return String(content || '').startsWith(WAKE_PREFIX);
}

function wakeLabel(content) {
  const count = /(\d+) delegated tasks finished/.exec(content);
  return count ? `Subagent results · ${count[1]} tasks` : 'Subagent results · 1 task';
}

/* Fills a .msg-user article with its body: markdown, or the wake notice. */
function fillUserBody(article, content) {
  if (!content) return;
  if (isWakeMessage(content)) {
    article.classList.add('msg-wake');
    const details = el('details', 'wake-details');
    const summary = el('summary', 'wake-summary');
    summary.append(svgIcon('branch', 'ic wake-icon'), el('span', '', wakeLabel(content)));
    const body = el('div', 'md wake-body');
    renderMarkdownInto(body, content.slice(WAKE_PREFIX.length).trim());
    details.append(summary, body);
    article.appendChild(details);
    return;
  }
  const body = el('div', 'md user-body');
  renderMarkdownInto(body, content);
  article.appendChild(body);
}

/* Compact elapsed label for the main assistant turn: 9s, 1m 05s, 1h 02m. */
export function formatRunDuration(ms) {
  const total = Math.max(0, Math.floor((Number(ms) || 0) / 1000));
  const hours = Math.floor(total / 3600);
  const minutes = Math.floor((total % 3600) / 60);
  const seconds = total % 60;
  if (hours) return `${hours}h ${String(minutes).padStart(2, '0')}m`;
  if (minutes) return `${minutes}m ${String(seconds).padStart(2, '0')}s`;
  return `${seconds}s`;
}

function syncRunDuration(turn, now = Date.now()) {
  if (!turn?.durationEl) return;
  const startedAt = Number(turn.startedAt) || 0;
  if (!startedAt) return;
  const endedAt = Number(turn.finishedAt) || now;
  turn.durationEl.textContent = formatRunDuration(Math.max(0, endedAt - startedAt));
}

function startRunDuration(turn) {
  syncRunDuration(turn);
  if (typeof setInterval !== 'function') return;
  turn.durationTimer = setInterval(() => syncRunDuration(turn), RUN_DURATION_TICK_MS);
}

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

export function renderMessage(message, fallbackProvider = '', editable = true, turnStartedAt = 0) {
  if (message.role === 'system') {
    const sub = parseSubagentPayload(message.content);
    if (sub) {
      if (runtime.collectingPersistedSubs) registerPersistedSubagent(sub, createSubagentCard(sub));
      return document.createDocumentFragment();
    }
    const note = el('div', 'msg msg-system', message.content);
    return note;
  }

  if (message.role === 'user') {
    const article = el('article', 'msg msg-user');
    if (message.id) article.dataset.messageId = message.id;
    fillUserBody(article, message.content);
    renderUserAttachments(article, message.attachments);
    if (editable && message.id && !isWakeMessage(message.content)) article.appendChild(createEditButton(article, message));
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
  if (PROVIDER_ORDER.includes(provider)) meta.appendChild(svgIcon(provider, 'ic speaker-icon'));
  meta.appendChild(el('span', `who prov-${provider}`, speaker || providerLabel(provider)));
  if (message.createdAt) meta.appendChild(el('span', 'time', formatClock(message.createdAt)));
  const startedAt = Number(turnStartedAt) || 0;
  if (startedAt && message.createdAt >= startedAt) {
    meta.appendChild(el('span', 'run-duration', formatRunDuration(message.createdAt - startedAt)));
  }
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

function historyButton(id, before) {
  const button = el('button', 'history-more', 'Load earlier messages');
  button.type = 'button';
  button.addEventListener('click', async () => {
    if (button.disabled) return;
    button.disabled = true;
    try {
      const page = await fetchThreadDetail(id, before);
      // The snapshot may have been replaced even within the same thread.
      if (state.currentThreadId !== id || button.parentNode !== dom.messagesInner) return;
      const box = dom.messages;
      const top = box.scrollTop;
      const height = box.scrollHeight;
      if (page.messages.length) {
        const fragment = historyFragment(page.messages, page.hasMore, !dom.messagesInner.querySelector('.msg-edit-btn'));
        dom.messagesInner.insertBefore(fragment, button);
        renderSubagentBar();
      }
      button.remove();
      box.scrollTop = top + box.scrollHeight - height;
      updateJumpButton();
    } catch (err) {
      button.disabled = false;
      if (button.parentNode === dom.messagesInner) toast(err.message, 'error');
    }
  });
  return button;
}

// Successful delegation calls already have a dedicated row in the drawer.
function isAgentTool(name, summary) {
  const tool = name === 'call_mcp_tool' ? String(summary || '').replace(/^(?:ramen|acp[-_]connector)\//, '') : name;
  return /^(?:mcp__(?:ramen|acp[-_]connector)__)?(?:delegate_task|task_result|wait_tasks|cancel_task|invoke_subagent)$/i.test(tool || '');
}

function historyFragment(messages, hasMore, allowEdit = true) {
  const latest = allowEdit && messages.findLast((m) => m.role === 'user' && m.id && !isWakeMessage(m.content));
  const fragment = document.createDocumentFragment();
  if (hasMore && messages[0]?.seq) fragment.appendChild(historyButton(state.currentThreadId, messages[0].seq));
  runtime.collectingPersistedSubs = true;
  try {
    if (!messages.length) fragment.appendChild(renderEmptyConversation());
    let toolBatch = [];
    let turnStartedAt = 0;
    const flushToolBatch = () => {
      if (!toolBatch.length) return;
      fragment.appendChild(renderPersistedToolGroup(toolBatch));
      toolBatch = [];
    };
    for (const message of messages) {
      if (message.role === 'tool_summary' || message.role === 'tool') {
        const { name, detail } = parseToolSummaryLine(message.content);
        if (!isAgentTool(name, detail) || TOOL_FAIL_STATUS_RE.test(detail)) toolBatch.push(message);
        continue;
      }
      flushToolBatch();
      if (message.role === 'user') {
        turnStartedAt = Number(message.createdAt) || 0;
      }
      const startedAt = message.role === 'assistant' ? turnStartedAt : 0;
      fragment.appendChild(renderMessage(message, '', message === latest, startedAt));
      if (message.role === 'assistant') turnStartedAt = 0;
    }
    flushToolBatch();
  } finally {
    runtime.collectingPersistedSubs = false;
  }
  return fragment;
}

export function renderMessages(messages, hasMore = false) {
  state.messages = messages.slice();
  persistedSubCards.clear();
  /* historyFragment batches every message into one DocumentFragment. */
  const fragment = historyFragment(messages, hasMore);
  dom.messagesInner.replaceChildren(fragment);
  /* Any in-flight streamed turn was just replaced; start fresh on the next delta. */
  disposeTurn(state.turn);
  state.turn = null;
  state.lastAssistantText = '';
  renderQuickReplies();
  scrollToBottom();
  updateJumpButton();
}

/* -------------------------------------------------- streaming turns */

/* Build the streaming assistant turn in the DOM from a live cache entry.
   Used both when switching to a running thread and after an SSE reconnect. */
export function seedLiveTurn(live, stickThread = true) {
  if (!live) return null;
  removeEmptyNote();
  const turn = createAssistantTurn({
    provider: live.provider || state.currentThread?.provider || '',
    model: live.model || state.currentThread?.model || '',
    startedAt: live.startedAt,
    turnId: live.turnId || '',
  });
  dom.messagesInner.appendChild(turn.root);
  state.turn = turn;

  if (live.thought) appendTurnThought(turn, live.thought);

  for (const tool of live.tools) {
    handleToolStart(turn, { toolId: tool.id, toolName: tool.name, summary: tool.summary });
    if (isFinalToolStatus(tool.status)) {
      handleToolEnd(turn, { toolId: tool.id, toolName: tool.name, status: tool.status, summary: tool.output || '' });
    }
  }

  for (const sub of live.subs) {
    handleSubagentUpdate({
      startedAt: sub.startedAt,
      finishedAt: sub.finishedAt,
      toolId: sub.taskId,
      toolName: sub.title,
      status: sub.status,
      summary: sub.summary,
      childThreadId: sub.childThreadId,
      native: sub.native,
      tools: sub.tools,
    });
  }

  if (live.text) {
    /* Hydration/reconnect must paint the snapshot text on this frame: waiting
       for a scheduled frame leaves a visibly blank bubble. */
    turn.textEl = el('div', 'md');
    turn.flow.appendChild(turn.textEl);
    turn.textRaw = live.text;
    turn.fullText = live.text;
    turn.mdCache = createStreamMarkdownCache();
    turn.toolsWrap = null;
    renderMarkdownIncremental(turn.textEl, turn.textRaw, turn.mdCache);
  }

  if (stickThread) scrollToBottom();
  return turn;
}

/* Fold a fresher live snapshot into an already-rendered streaming turn without
   replacing its DOM (keeps open <details>, selection, and scroll position). */
export function patchLiveTurn(turn, live, stick = true) {
  if (!turn || !live || turn.finished) return turn;
  if (live.turnId) turn.turnId = live.turnId;

  const liveThought = String(live.thought || '');
  if (liveThought) {
    const known = String(turn.thoughtBody?.textContent || '') + String(turn.thoughtBuffer || '');
    if (liveThought.length > known.length && liveThought.startsWith(known)) {
      appendTurnThought(turn, liveThought.slice(known.length));
    }
  }

  for (const tool of live.tools || []) {
    handleToolStart(turn, { toolId: tool.id, toolName: tool.name, summary: tool.summary });
    if (isFinalToolStatus(tool.status)) {
      handleToolEnd(turn, { toolId: tool.id, toolName: tool.name, status: tool.status, summary: tool.output || '' });
    }
  }

  for (const sub of live.subs || []) {
    handleSubagentUpdate({
      startedAt: sub.startedAt,
      finishedAt: sub.finishedAt,
      toolId: sub.taskId,
      toolName: sub.title,
      status: sub.status,
      summary: sub.summary,
      childThreadId: sub.childThreadId,
      native: sub.native,
      tools: sub.tools,
    });
  }

  const liveText = String(live.text || '');
  if (liveText && liveText !== turn.fullText) {
    if (liveText.length > turn.fullText.length && liveText.startsWith(turn.fullText)) {
      appendTurnText(turn, liveText.slice(turn.fullText.length));
    } else if (!turn.fullText.startsWith(liveText)) {
      turn.fullText = liveText;
      if (!turn.textEl) {
        turn.textEl = el('div', 'md');
        turn.flow.appendChild(turn.textEl);
        turn.textRaw = '';
        turn.mdCache = createStreamMarkdownCache();
        turn.toolsWrap = null;
      }
      turn.textRaw = liveText;
      if (!turn.mdCache) turn.mdCache = createStreamMarkdownCache();
      cancelTurnRender(turn);
      renderMarkdownIncremental(turn.textEl, turn.textRaw, turn.mdCache);
    }
  }

  if (stick) scrollToBottom();
  return turn;
}

export function createAssistantTurn(selection) {
  const root = el('article', 'msg msg-assistant is-streaming');
  const meta = el('div', 'msg-meta');
  const provider = selection?.provider || '';
  const startedAt = Number(selection?.startedAt) || Date.now();
  const speaker = selection?.model ? modelLabel(provider, selection.model) : '';
  if (PROVIDER_ORDER.includes(provider)) meta.appendChild(svgIcon(provider, 'ic speaker-icon'));
  meta.appendChild(el('span', `who prov-${provider}`, speaker || providerLabel(provider)));
  meta.appendChild(el('span', 'time', formatClock(startedAt)));
  const durationEl = el('span', 'run-duration');
  meta.appendChild(durationEl);
  root.appendChild(meta);

  const thought = el('details', 'thought');
  thought.hidden = true;
  /* Stays closed until the user opens it; the label still shows progress. */
  const summary = el('summary');
  summary.appendChild(el('span', 'chev'));
  summary.appendChild(el('span', 'thought-label', 'Thinking…'));
  const thoughtBody = el('div', 'thought-body');
  thought.append(summary, thoughtBody);
  root.appendChild(thought);

  let createdTurn = null;
  thought.addEventListener('toggle', () => {
    if (createdTurn && thought.open) flushTurnThought(createdTurn);
  });

  const flow = el('div', 'flow');
  root.appendChild(flow);

  createdTurn = {
    root,
    meta,
    flow,
    thought,
    thoughtBody,
    toolsWrap: null,
    textEl: null,
    textRaw: '',
    fullText: '',
    tools: new Map(),
    agentTools: new Set(),
    toolGroups: [],
    turnId: selection?.turnId || '',
    renderTimer: 0,
    renderUseRaf: false,
    mdCache: null,
    thoughtBuffer: '',
    thoughtFrame: 0,
    startedAt,
    finishedAt: 0,
    durationEl,
    durationTimer: 0,
    finished: false,
  };
  startRunDuration(createdTurn);
  return createdTurn;
}

export function beginTurn(selection) {
  const turn = createAssistantTurn(selection);
  removeEmptyNote();
  state.lastAssistantText = '';
  state.turn = turn;
  dom.messagesInner.appendChild(turn.root);
  if (isNearBottom()) scrollToBottom();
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
  if (state.turn && !state.turn.finished) {
    if (!state.turn.turnId) {
      const live = state.liveTurns.get(state.currentThreadId);
      if (live?.turnId) state.turn.turnId = live.turnId;
    }
    return state.turn;
  }
  const live = state.liveTurns.get(state.currentThreadId);
  return beginTurn({
    ...state.selection,
    startedAt: live?.startedAt,
    turnId: live?.turnId || '',
  });
}

export const RENDER_THROTTLE_MS = 75;

export function createStreamMarkdownCache() {
  return { completeText: '', tailText: '', tailNodes: [] };
}

/* Render only the trailing active markdown block; completed top-level blocks
   keep their DOM nodes (and highlighted code) across streaming ticks. */
export function renderMarkdownIncremental(container, text, cache) {
  const memo = cache || createStreamMarkdownCache();
  const { complete, tail } = splitMarkdownText(text);

  if (!complete.startsWith(memo.completeText)) {
    for (const node of memo.tailNodes || []) node.remove();
    container.replaceChildren();
    memo.completeText = '';
    memo.tailText = '';
    memo.tailNodes = [];
  }

  let deltaComplete = complete.slice(memo.completeText.length);
  let promotedTail = false;
  const oldCore = memo.tailText ? memo.tailText.replace(TRAILING_BLANK_RE, '') : '';
  const tailOffset = memo.completeText.length + (memo.completeText ? 1 : 0);
  const oldTailNodes = memo.tailNodes || [];
  if (oldCore && oldTailNodes.length
    && oldTailNodes.every((node) => node.parentNode === container)
    && complete.length >= tailOffset + oldCore.length
    && complete.slice(tailOffset, tailOffset + oldCore.length) === oldCore) {
    const suffix = complete.slice(tailOffset);
    const suffixLines = suffix.split('\n');
    const firstEnd = markdownBlockEnd(suffixLines, 0);
    const firstBlock = suffixLines.slice(0, firstEnd).join('\n').replace(TRAILING_BLANK_RE, '');
    if (firstBlock === oldCore) {
      promotedTail = true;
      deltaComplete = complete.slice(tailOffset + oldCore.length);
      memo.tailNodes = [];
    }
  }
  if (!promotedTail) {
    for (const node of oldTailNodes) node.remove();
    memo.tailNodes = [];
  }

  if (deltaComplete.trim()) {
    container.appendChild(renderMarkdown(deltaComplete));
  }

  let tailNodes = [];
  if (tail.trim()) {
    const tailFrag = renderMarkdown(tail);
    tailNodes = [...tailFrag.childNodes];
    container.appendChild(tailFrag);
  }
  memo.completeText = complete;
  memo.tailText = tail;
  memo.tailNodes = tailNodes;
  return memo;
}

function cancelTurnRender(turn) {
  if (!turn) return;
  const timer = turn.renderTimer;
  if (timer) {
    if (turn.renderUseRaf && typeof cancelAnimationFrame === 'function') cancelAnimationFrame(timer);
    else clearTimeout(timer);
  }
  turn.renderTimer = 0;
  turn.renderUseRaf = false;
}

export function scheduleTurnRender(turn) {
  if (!turn || turn.renderTimer) return;
  const run = () => {
    turn.renderTimer = 0;
    turn.renderUseRaf = false;
    if (!turn.textEl) return;
    const stick = isNearBottom();
    if (!turn.mdCache) turn.mdCache = createStreamMarkdownCache();
    renderMarkdownIncremental(turn.textEl, turn.textRaw, turn.mdCache);
    if (stick) scrollToBottom();
    updateJumpButton();
  };
  if (typeof requestAnimationFrame === 'function') {
    turn.renderUseRaf = true;
    turn.renderTimer = requestAnimationFrame(run);
  } else if (typeof setTimeout === 'function') {
    turn.renderUseRaf = false;
    turn.renderTimer = setTimeout(run, 16);
  } else {
    run();
  }
}

export function appendTurnText(turn, text) {
  if (!text) return;
  if (!turn.textEl) {
    turn.textEl = el('div', 'md');
    turn.flow.appendChild(turn.textEl);
    turn.textRaw = '';
    turn.mdCache = createStreamMarkdownCache();
    turn.toolsWrap = null;
  }
  turn.textRaw += text;
  turn.fullText += text;
  scheduleTurnRender(turn);
}

/* Finalize the current text block so later tool cards / text keep true order. */
export function flushTextBoundary(turn) {
  if (!turn.textEl) return;
  cancelTurnRender(turn);
  if (turn.mdCache) renderMarkdownIncremental(turn.textEl, turn.textRaw, turn.mdCache);
  else renderMarkdownInto(turn.textEl, turn.textRaw);
  turn.mdCache = null;
  if (!turn.textRaw.trim()) turn.textEl.remove();
  turn.textEl = null;
  turn.textRaw = '';
}

function scheduleTurnThoughtFrame(turn) {
  if (turn.thoughtFrame) return;
  const run = () => {
    turn.thoughtFrame = 0;
    flushTurnThought(turn);
  };
  if (typeof requestAnimationFrame === 'function') turn.thoughtFrame = requestAnimationFrame(run);
  else if (typeof setTimeout === 'function') turn.thoughtFrame = setTimeout(run, 16);
  else run();
}

export function flushTurnThought(turn, force = false) {
  if (!turn || !turn.thoughtBuffer) return;
  if (!force && !turn.thought?.open) return;
  const chunk = turn.thoughtBuffer;
  turn.thoughtBuffer = '';
  if (!turn.thoughtBody) return;
  const stick = isNearBottom();
  /* Append a text node instead of re-reading and replacing all of textContent. */
  turn.thoughtBody.appendChild(document.createTextNode(chunk));
  if (turn.thought?.open && stick) scrollToBottom();
}

export function appendTurnThought(turn, text) {
  if (!text || !turn) return;
  if (turn.thought.hidden) turn.thought.hidden = false;
  turn.thoughtBuffer += text;
  if (!turn.thought.open) return;
  scheduleTurnThoughtFrame(turn);
}

export function toolsContainer(turn) {
  if (!turn.toolsWrap) {
    /* Collapsed by default: the head keeps updating ("Working…", then a
       bucketed summary), but the pills only appear when the user clicks. */
    const group = el('details', 'tool-group is-running');
    const head = el('summary', 'tool-group-head');
    const label = el('span', 'tool-group-label', 'Working…');
    head.append(svgIcon('pulse', 'ic activity-icon'), label, svgIcon('chevron', 'ic tool-group-chev'));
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
  let runningCount = 0;
  let currentRunning = null;
  for (const item of items) {
    if (String(item.state || item.status || '').toLowerCase() === 'running') {
      runningCount += 1;
      currentRunning = item;
    }
  }

  /* A failed tool call is routine work, not a failed turn: keep the group
     calm and completed once nothing is running so its header never turns
     into a lingering red alarm. */
  const running = runningCount > 0;
  wrap.group.classList.toggle('is-running', running);
  wrap.group.classList.remove('is-failed');
  wrap.group.classList.toggle('is-done', !running);
  if (runningCount) {
    const desc = describeTool(currentRunning.name, currentRunning.detail);
    wrap.label.textContent = total > 1 ? `${desc}… (${total} steps)` : `${desc}…`;
  } else {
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
  if (TOOL_FAIL_STATUS_RE.test(value)) return 'failed';
  if (TOOL_CANCEL_STATUS_RE.test(value)) return 'cancelled';
  return 'done';
}

export function handleToolStart(turn, event) {
  if (isAgentTool(event.toolName, event.summary)) {
    if (event.toolId) turn.agentTools.add(event.toolId);
    return;
  }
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
  } else if (event.summary && event.summary !== tool.detail) {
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
  if ((turn.agentTools.delete(event.toolId) || isAgentTool(event.toolName, event.summary))
      && !TOOL_FAIL_STATUS_RE.test(event.status)) return;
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
  line.append(svgIcon('pulse', 'ic activity-icon'), el('span', 'activity-label', activitySummary(info)), svgIcon('chevron', 'ic activity-chev'));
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

/* A thought can share one activity line with a tool group only when nothing
   sits between them: the thought is either a direct sibling of the group, or
   it renders just above `flow`, whose first child is that group. Assistant
   text in between means the group belongs to a later part of the message. */
function thoughtTouchesGroup(turn, thoughtEl, group) {
  if (!thoughtEl || !group || group.parentNode !== turn.flow) return false;
  const siblings = thoughtEl.parentNode ? [...(thoughtEl.parentNode.children || [])] : [];
  const next = siblings[siblings.indexOf(thoughtEl) + 1] || null;
  if (next === group) return true;
  return next === turn.flow && (turn.flow.children[0] || null) === group;
}

export function updateJumpButton() {
  const button = dom.jumpBtn;
  if (!button) return;
  const box = dom.messages;
  const away = box ? box.scrollHeight - box.scrollTop - box.clientHeight > 180 : false;
  button.hidden = !(state.currentThreadId && away);
}

export function disposeTurn(turn) {
  if (!turn) return;
  if (turn.renderTimer) cancelTurnRender(turn);
  else turn.renderTimer = 0;
  if (turn.thoughtFrame) {
    if (typeof cancelAnimationFrame === 'function') cancelAnimationFrame(turn.thoughtFrame);
    else clearTimeout(turn.thoughtFrame);
    turn.thoughtFrame = 0;
  }
  if (turn.durationTimer) {
    clearInterval(turn.durationTimer);
    turn.durationTimer = 0;
  }
}

export function finishTurn(turn, at = Date.now()) {
  if (!turn || turn.finished) return;
  turn.finished = true;
  turn.finishedAt = Number(at) || Date.now();
  disposeTurn(turn);
  syncRunDuration(turn, turn.finishedAt);

  if (turn.textEl) {
    if (turn.mdCache) renderMarkdownIncremental(turn.textEl, turn.textRaw, turn.mdCache);
    else renderMarkdownInto(turn.textEl, turn.textRaw);
    turn.mdCache = null;
    if (!turn.textRaw.trim()) {
      turn.textEl.remove();
      turn.textEl = null;
    }
  }
  flushTurnThought(turn, true);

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
  /* Fold a thought with the single closed tool group that immediately follows
     it. A lone tool group keeps its own descriptive summary, and assistant
     text between them means the group belongs to a later part of the message. */
  if (thoughtEl && toolGroups.length === 1 && !toolGroups[0].open
      && thoughtTouchesGroup(turn, thoughtEl, toolGroups[0])) {
    foldActivity(turn, thoughtEl, toolGroups, {
      thought: true,
      tools: toolItems.length,
      failed: toolItems.filter((tool) => tool.state === 'failed').length,
    });
  }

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
  state.lastAssistantText = turn.fullText || '';
  if (state.turn === turn) state.turn = null;
  if (isNearBottom()) scrollToBottom();
}

export function appendUserMessage(content, optimistic = false, attachments = [], beforeNode = null) {
  const wasNearBottom = isNearBottom();
  const article = el('article', 'msg msg-user');
  fillUserBody(article, content);
  renderUserAttachments(article, attachments);
  if (beforeNode && beforeNode.parentNode === dom.messagesInner) {
    dom.messagesInner.insertBefore(article, beforeNode);
  } else {
    dom.messagesInner.appendChild(article);
  }
  if (optimistic) {
    article._rawText = String(content || '');
    if (state.currentThreadId) {
      state.pendingUserEchoes.push({ threadId: state.currentThreadId, text: content, node: article });
    }
  }
  /* Wake notices arrive while reading history: never yank the scroll position. */
  if (!isWakeMessage(content) || wasNearBottom) scrollToBottom();
  return article;
}

/* ------------------------------------------------------ edit & resend */

export function messageEditingBlocked(threadId = state.currentThreadId) {
  if (!threadId) return true;
  if (state.runningThreads.has(threadId)) return true;
  const thread = state.currentThread;
  if (thread?.id === threadId && thread.status === 'running') return true;
  return false;
}

export function syncMessageEditState() {
  const blocked = messageEditingBlocked();
  const buttons = dom.messagesInner?.querySelectorAll?.('.msg-edit-btn') || [];
  for (const button of buttons) {
    const article = button.parentNode;
    if (article?.classList?.contains?.('is-editing')) continue;
    button.disabled = blocked;
    button.hidden = blocked;
  }
}

export function attachEditButton(article, message) {
  if (!article || !message?.id || isWakeMessage(message.content)) return null;
  if (article.dataset && !article.dataset.messageId) article.dataset.messageId = message.id;
  const existing = article.querySelector?.('.msg-edit-btn');
  if (existing) return existing;
  const button = createEditButton(article, message);
  article.appendChild(button);
  return button;
}

function createEditButton(article, message) {
  const button = el('button', 'msg-edit-btn', 'Edit');
  button.type = 'button';
  button.title = 'Edit and resend';
  button.setAttribute('aria-label', 'Edit message');
  const blocked = messageEditingBlocked();
  button.disabled = blocked;
  button.hidden = blocked;
  button.addEventListener('click', (event) => {
    event?.preventDefault?.();
    event?.stopPropagation?.();
    if (!message.id || messageEditingBlocked()) return;
    openMessageEditor(article, message, button);
  });
  return button;
}

function openMessageEditor(article, message, editButton) {
  if (!article || article.classList.contains('is-editing')) return;
  const threadId = state.currentThreadId;
  if (!threadId || !message?.id || messageEditingBlocked(threadId)) return;

  article.classList.add('is-editing');
  editButton.hidden = true;
  editButton.disabled = true;
  const body = article.querySelector('.user-body');
  if (body) body.hidden = true;

  const form = el('div', 'msg-edit-form');
  const input = el('textarea', 'msg-edit-input');
  input.value = String(message.content || '');
  input.rows = 2;
  input.setAttribute('aria-label', 'Edit prompt');
  const actions = el('div', 'msg-edit-actions');
  const checkpoint = state.checkpoint;
  let revertBox;
  if (checkpoint?.count > 0 && !checkpoint.undo && !checkpoint.notice &&
      (!checkpoint.seq || !message.seq || checkpoint.seq === message.seq)) {
    const label = el('label', 'msg-edit-revert');
    revertBox = el('input', 'msg-edit-checkbox');
    revertBox.type = 'checkbox';
    revertBox.checked = true;
    label.append(revertBox, el('span', '', `Revert ${checkpoint.count} file${checkpoint.count === 1 ? '' : 's'}`));
    actions.appendChild(label);
  }
  const resend = el('button', 'btn btn-primary msg-edit-resend', 'Resend');
  resend.type = 'button';
  const cancel = el('button', 'btn btn-ghost msg-edit-cancel', 'Cancel');
  cancel.type = 'button';
  actions.append(resend, cancel);
  form.append(input, actions);
  article.appendChild(form);

  const close = () => {
    form.remove();
    article.classList.remove('is-editing');
    if (body) body.hidden = false;
    const blocked = messageEditingBlocked(threadId);
    editButton.hidden = blocked;
    editButton.disabled = blocked;
  };

  const submit = async () => {
    if (form._submitting) return;
    if (messageEditingBlocked(threadId) || state.currentThreadId !== threadId) {
      toast('Wait for the active turn to finish before editing.', 'info');
      return;
    }
    const content = input.value.trim();
    const hasAttachments = Array.isArray(message.attachments) && message.attachments.length > 0;
    if (!content && !hasAttachments) {
      toast('Prompt cannot be empty.', 'error');
      return;
    }
    const selection = /** @type {{ provider?: string, model?: string }} */ (state.selection || {});
    const provider = selection.provider || state.currentThread?.provider || '';
    const model = selection.model || state.currentThread?.model || '';
    const revert = Boolean(revertBox?.checked);
    if (revertBox) revertBox.disabled = true;
    form._submitting = true;
    input.disabled = true;
    resend.disabled = true;
    cancel.disabled = true;
    try {
      await api(
        `/api/threads/${encodeURIComponent(threadId)}/messages/${encodeURIComponent(message.id)}/edit`,
        { method: 'POST', body: { content, provider, model, revert, checkpoint_id: revert ? checkpoint.id : undefined } },
      );
      if (state.currentThreadId !== threadId) return;
      if (revert) refreshDiffBadge(true);
      await loadThreadDetail(threadId);
    } catch (err) {
      if (revertBox) revertBox.disabled = false;
      form._submitting = false;
      input.disabled = false;
      resend.disabled = false;
      cancel.disabled = false;
      toast(err?.message || 'Could not edit message.', 'error');
    }
  };

  resend.addEventListener('click', (event) => {
    event?.preventDefault?.();
    event?.stopPropagation?.();
    submit();
  });
  cancel.addEventListener('click', (event) => {
    event?.preventDefault?.();
    event?.stopPropagation?.();
    close();
  });
  input.addEventListener('keydown', (event) => {
    if ((event.metaKey || event.ctrlKey) && event.key === 'Enter') {
      event.preventDefault?.();
      submit();
    } else if (event.key === 'Escape') {
      event.preventDefault?.();
      event.stopPropagation?.();
      close();
    }
  });
  input.focus?.();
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
