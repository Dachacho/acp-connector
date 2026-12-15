/* acp-connector web UI — subagents module. Native ES module, zero build step. */
import { dom, el, isNearBottom, loadingNote, persistedSubCards, scrollToBottom, state, svgIcon } from './state.js';
import { closeThreadStream, openThreadStream } from './streams.js';
import { isFinalToolStatus, liveHasContent, liveTurnFromSnapshot, mergeLiveTurn } from './live.js';
import { mergeActiveTools, pick } from './normalize.js';
import { renderMarkdownInto } from './markdown.js';
import { renderThreads } from './sidebar.js';
import { fetchThreadDetail, isThreadRunning, markThreadRunning, selectThread } from './main.js';
import { createStreamMarkdownCache, renderMarkdownIncremental, renderMessage, flushTextBoundary, createToolPill, toolStateFromStatus, syncToolGroupHeader } from './timeline.js';
import { appendToolToGroup, renderPersistedToolGroup, shortenToolDetail } from './tools.js';

const SUBAGENT_SUMMARY_LIMIT = 280;
const SUBAGENT_CRLF_RE = /\r\n?/g;
const SUBAGENT_FENCE_RE = /^\s{0,3}(```+|~~~+)\s*(.*)$/;
const STATUS_ERROR_RE = /fail|error/;
const STATUS_CANCELLED_RE = /cancel|interrupt|abort/;
const STATUS_DONE_RE = /complete|done|success|finish/;
const STATUS_DONE_IDLE_RE = /complete|done|success|finish|idle/;

/* Server summaries keep only the newest 280 runes. That slice can begin in
   the middle of a line, table row, or code fence, so repair the leading
   fragment when the summary is shown as a fallback preview. */
function summaryMarkdown(text) {
  const source = String(text ?? '').replace(SUBAGENT_CRLF_RE, '\n').trim();
  if (!source) return '';
  if ([...source].length < SUBAGENT_SUMMARY_LIMIT) return source;
  let body = source;
  const firstBreak = body.indexOf('\n');
  if (firstBreak > 0) body = body.slice(firstBreak + 1);
  const lines = body.split('\n');
  let open = null;
  let openIndex = -1;
  for (let i = 0; i < lines.length; i += 1) {
    const match = SUBAGENT_FENCE_RE.exec(lines[i]);
    if (!match) continue;
    const char = match[1][0];
    const length = match[1].length;
    const info = match[2].trim();
    if (!open) {
      open = { char, length, info };
      openIndex = i;
    } else if (char === open.char && length >= open.length && !info) {
      open = null;
      openIndex = -1;
    }
  }
  if (open) {
    if (open.info) {
      lines.push(open.char.repeat(open.length));
    } else if (openIndex > 0) {
      /* A bare fence closing a block whose opener was truncated away. */
      lines.unshift(open.char.repeat(open.length));
    } else {
      lines.splice(openIndex, 1);
    }
    body = lines.join('\n');
  }
  return body.trimStart();
}

function syncSubagentSummaryVisibility(card) {
  if (!card?.summary) return;
  if (!card.summaryHasContent) {
    card.summary.hidden = true;
    return;
  }
  if (card.native) {
    card.summary.hidden = false;
    return;
  }
  const live = card.childId ? state.liveTurns.get(card.childId) : null;
  card.summary.hidden = Boolean(card.hasTranscript || liveHasContent(live));
}

function renderSubagentSummary(card, text) {
  if (!card?.summary) return;
  const raw = String(text || '');
  if (!raw || raw === card.lastText) return;
  const markdown = summaryMarkdown(raw);
  renderMarkdownInto(card.summary, markdown);
  card.lastText = raw;
  card.summaryHasContent = Boolean(markdown.trim());
  card.summary.classList.toggle('is-truncated', [...raw.trim()].length >= SUBAGENT_SUMMARY_LIMIT);
  syncSubagentSummaryVisibility(card);
}

function renderSubagentTranscript(messages, provider) {
  const wrap = el('div', 'subagent-messages');
  const frag = document.createDocumentFragment();
  let toolBatch = [];
  const flushToolBatch = () => {
    if (!toolBatch.length) return;
    frag.appendChild(renderPersistedToolGroup(toolBatch));
    toolBatch = [];
  };
  for (const message of messages || []) {
    if (message.role === 'tool_summary' || message.role === 'tool') {
      toolBatch.push(message);
      continue;
    }
    flushToolBatch();
    frag.appendChild(renderMessage(message, provider, false));
  }
  flushToolBatch();
  wrap.appendChild(frag);
  return wrap;
}

export function subStatusClass(status) {
  const value = String(status || '').toLowerCase();
  if (STATUS_ERROR_RE.test(value)) return 'error';
  if (STATUS_CANCELLED_RE.test(value)) return 'cancelled';
  if (STATUS_DONE_IDLE_RE.test(value)) return 'done';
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
      native: Boolean(item.native || prev?.native),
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

  const frag = document.createDocumentFragment();
  const pill = el('span', 'bar-wait-pill');
  const label = parentRunning
    ? `Waiting on ${running.length} subagent${running.length === 1 ? '' : 's'}…`
    : `${running.length} subagent${running.length === 1 ? '' : 's'} running`;
  pill.appendChild(el('span', '', label));
  frag.appendChild(pill);

  for (const child of running) {
    const card = el('button', 'bar-card is-running');
    card.type = 'button';
    card.addEventListener('click', () => inspectAgent(child));
    card.appendChild(el('span', 't', child.title || child.id));
    card.title = `${child.title || child.id} (running)`;
    frag.appendChild(card);
  }
  dom.subagentBar.appendChild(frag);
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
  return '';
}

export async function ensureSubagentDetail(card) {
  if (!card) return;
  const request = ++card.request;

  /* Native ACP subagents live entirely on the parent session: there is no
     child thread to resolve, fetch, or stream. */
  if (card.native) {
    renderSubagentToolList(card);
    syncSubagentSummaryVisibility(card);
    return;
  }

  if (!card.childId) {
    card.hasTranscript = false;
    card.detail.replaceChildren(loadingNote('Loading delegated thread…'));
    syncSubagentSummaryVisibility(card);
    const resolved = await resolveChildThreadId(card.title).catch(() => '');
    if (request !== card.request) return;
    card.childId = resolved;
  }
  if (!card.childId) {
    card.hasTranscript = false;
    card.detail.replaceChildren(el('div', 'subagent-hint',
      'This child thread has not been created yet. Reopen the pane in a moment.'));
    syncSubagentSummaryVisibility(card);
    return;
  }

  const childId = card.childId;
  if (agentPane?.card === card) agentPane.title.disabled = false;
  const running = card.root.classList.contains('is-running');
  if (running) ensureSubagentStream(card);
  if (!running && card.loaded && card.loadedFor === childId) {
    refreshSubagentLive(card);
    return;
  }

  card.hasTranscript = false;
  card.detail.replaceChildren(loadingNote('Loading delegated thread…'));
  syncSubagentSummaryVisibility(card);

  try {
    const { messages, thread, activeTurn } = await fetchThreadDetail(childId);
    if (request !== card.request) return;
    card.loaded = true;
    card.loadedFor = childId;

    if (activeTurn) {
      const remote = liveTurnFromSnapshot(activeTurn, thread, childId);
      state.liveTurns.set(childId, mergeLiveTurn(remote, state.liveTurns.get(childId)));
      markThreadRunning(childId);
    }
    refreshSubagentLive(card);

    const live = state.liveTurns.get(childId);
    if (!messages.length && !liveHasContent(live)) {
      card.hasTranscript = false;
      card.detail.replaceChildren(el('div', 'subagent-hint', 'The delegated thread has no messages yet.'));
      syncSubagentSummaryVisibility(card);
      return;
    }

    const parts = [];
    if (messages.length) {
      parts.push(renderSubagentTranscript(messages, thread?.provider || 'opencode'));
      card.hasTranscript = true;
    } else {
      card.hasTranscript = false;
    }
    card.detail.replaceChildren(...parts);
    syncSubagentSummaryVisibility(card);
    if (agentPane?.card === card) card.body.scrollTop = card.body.scrollHeight;
  } catch (err) {
    if (request !== card.request) return;
    card.hasTranscript = false;
    card.detail.replaceChildren(el('div', 'error-note', err.message || 'Could not load the delegated thread.'));
    syncSubagentSummaryVisibility(card);
  }
}

export function subStatusFromEvent(status) {
  const value = String(status || '').toLowerCase();
  if (STATUS_ERROR_RE.test(value)) return 'error';
  if (STATUS_CANCELLED_RE.test(value)) return 'cancelled';
  if (STATUS_DONE_RE.test(value)) return 'done';
  return 'running';
}

export const SUB_BADGES = { running: 'running', done: 'done', error: 'failed', cancelled: 'cancelled' };

/* Persisted subagent cards and live subagent_update cards share this builder,
   so a delegated task looks identical whether it arrived over SSE or from the
   transcript. `seed.childThreadId` wires Open → without an extra lookup. */
export function createSubagentCard(seed = {}) {
  const taskId = String(seed.taskId || seed.childThreadId || seed.title || 'subagent');
  const native = Boolean(seed.native);
  const root = el('div', `subagent-card is-running${native ? ' is-native' : ''}`);
  root.dataset.task = taskId;

  const head = el('button', 'subagent-head');
  head.type = 'button';
  head.setAttribute('aria-expanded', 'false');
  head.appendChild(svgIcon('branch', 'ic agent-icon'));
  head.appendChild(el('span', 'subagent-name', seed.title || 'subagent'));
  const badge = el('span', 'subagent-badge', 'running');
  const chevron = svgIcon('chevron', 'ic agent-chevron');
  head.append(badge, chevron);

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
    head,
    childId: String(seed.childThreadId || ''),
    lastText: '',
    summaryHasContent: false,
    hasTranscript: false,
    title: String(seed.title || ''),
    native,
    tools: mergeActiveTools([], seed.tools, seed.subagentTool),
    request: 0,
    loaded: false,
    loadedFor: '',
  };
  summary.hidden = true;

  head.addEventListener('click', () => {
    if (agentPane?.card === card) closeAgentPane();
    else openSubagentChat(card);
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

export function setCardNative(card, native) {
  if (!card) return;
  if (native) card.native = true;
  card.root.classList.toggle('is-native', Boolean(card.native));
}

export function applySubagentCardState(card, event = {}) {
  if (!card?.root) return;
  // A parent snapshot may have rebuilt the timeline since the pane opened.
  const inspected = agentPane?.card;
  if (inspected && inspected !== card && card.taskId === inspected.taskId
      && (card.native || card.childId === inspected.childId)) {
    applySubagentCardState(inspected, event);
  }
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
  const statusClass = subStatusFromEvent(event.status);
  card.root.classList.remove('is-running', 'is-done', 'is-error', 'is-cancelled');
  card.root.classList.add(`is-${statusClass}`);
  card.badge.textContent = SUB_BADGES[statusClass] || statusClass;
  if (event.title) {
    card.title = String(event.title);
    const nameEl = card.root.querySelector('.subagent-name');
    if (nameEl) nameEl.textContent = card.title;
  }
  if (inspected !== card) card.root.title = 'Open subagent in split view';

  const text = String(event.summary || event.text || event.error || '');
  renderSubagentSummary(card, text);
  syncSubagentSummaryVisibility(card);
  renderSubagentToolList(card);
  if (inspected === card) {
    agentPane.title.textContent = card.title;
    agentPane.status.textContent = card.badge.textContent;
    if (statusClass === 'running' && !card.native && childId && !state.subagentStreams.has(childId)) {
      ensureSubagentDetail(card);
    }
  }
  if (statusClass !== 'running') {
    /* Terminal update: refetch the transcript so the final message lands
       in the pane instead of relying on the (now-cleared) live cache. */
    card.loaded = false;
    card.loadedFor = '';
    if (agentPane?.card === card && !card.native) ensureSubagentDetail(card);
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
    if (card.root.classList.contains('is-running') && !card.lastText) {
      card.toolsWrap.appendChild(el('div', 'subagent-tools-hint', 'Waiting for subagent activity…'));
    }
    return;
  }
  const list = el('div', 'subagent-tools-list');
  const frag = document.createDocumentFragment();
  for (const tool of tools) {
    const row = el('div', 'subagent-tool');
    row.appendChild(el('span', 'subagent-tool-name', tool.name || 'tool'));
    if (tool.summary) row.appendChild(el('span', 'subagent-tool-summary', tool.summary));
    frag.appendChild(row);
  }
  list.appendChild(frag);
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
  const threadId = state.currentThreadId;
  const hadRunningSub = threadId ? runningSubagentsFor(threadId).length > 0 : false;
  if (!native) syncCurrentChildStatus(event);

  /* Dedupe against persisted cards: the transcript already owns this task. */
  if (syncPersistedSubagent(event)) {
    syncTurnWaitingBanner(turn);
    renderSubagentBar();
    const hasRunningSub = threadId ? runningSubagentsFor(threadId).length > 0 : false;
    if (hasRunningSub !== hadRunningSub) renderThreads();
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
  const hasRunningSub = threadId ? runningSubagentsFor(threadId).length > 0 : false;
  if (hasRunningSub !== hadRunningSub) renderThreads();
  if (stick) scrollToBottom();
}

let agentPane = null;

function inspectAgent(sub) {
  const card = state.turn?.subs.get(sub.taskId) || persistedSubCards.get(sub.taskId)
    || persistedSubCards.get(sub.id)
    || [...(state.turn?.subs.values() || [])].find(item => sub.id && item.childId === sub.id);
  openSubagentChat(card || createSubagentCard({ ...sub, childThreadId: sub.id }));
}

export function closeAgentPane() {
  if (!agentPane) return;
  const { pane, card } = agentPane;
  agentPane = null;
  card.request++;
  card.head.setAttribute('aria-expanded', 'false');
  card.root.title = 'Open subagent in split view';
  card.root.appendChild(card.body);
  const restoreFocus = pane.contains?.(document.activeElement);
  pane.remove();
  if (restoreFocus) card.head.focus?.({ preventScroll: true });
  closeSubagentStream(card.childId);
}

export function openSubagentChat(card) {
  if (!card || agentPane?.card === card) return;
  closeAgentPane();
  const pane = el('aside', 'agent-pane');
  pane.setAttribute('aria-label', 'Subagent activity');
  const head = el('div', 'agent-pane-head');
  const title = el(card.native ? 'span' : 'button', 'subagent-name', card.title || 'Subagent');
  if (!card.native) {
    title.type = 'button';
    title.title = 'Open full chat';
    title.disabled = !card.childId;
    title.addEventListener('click', () => selectThread(card.childId));
  }
  const status = el('span', 'subagent-badge', card.badge.textContent);
  const close = el('button', 'agent-close', '×');
  close.type = 'button';
  close.setAttribute('aria-label', 'Close subagent view');
  close.addEventListener('click', closeAgentPane);
  head.append(svgIcon('branch', 'ic agent-icon'), title, status);
  head.appendChild(close);
  agentPane = { pane, card, title, status };
  card.head.setAttribute('aria-expanded', 'true');
  card.root.title = 'Close subagent view';
  pane.append(head, card.body);
  dom.app.appendChild(pane);
  syncSubagentSummaryVisibility(card);
  close.focus?.({ preventScroll: true });
  ensureSubagentDetail(card);
}

export function finishAgentPane(threadId, status) {
  if (agentPane?.card.childId !== threadId) return;
  applySubagentCardState(agentPane.card, { status });
}

/* Share the child stream with the sidebar while the pane is open. */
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
  closeAgentPane();
  for (const childId of [...state.subagentStreams]) closeSubagentStream(childId);
}

export function refreshSubagentLive(card) {
  if (!card?.liveWrap) return;
  const live = card.childId ? state.liveTurns.get(card.childId) : null;
  const box = card.body;
  const follow = box.scrollHeight - box.scrollTop - box.clientHeight < 80;
  renderLiveInline(card.liveWrap, live);
  syncSubagentSummaryVisibility(card);
  if (follow && agentPane?.card === card) box.scrollTop = box.scrollHeight;
}

const PENDING_SUBAGENT_REFRESH = new Set();

let subagentRefreshFrame = 0;

function flushOpenSubagentLive(threadId) {
  if (agentPane?.card.childId === threadId) refreshSubagentLive(agentPane.card);
}

function runSubagentRefreshFrame() {
  subagentRefreshFrame = 0;
  const pending = [...PENDING_SUBAGENT_REFRESH];
  PENDING_SUBAGENT_REFRESH.clear();
  for (const threadId of pending) flushOpenSubagentLive(threadId);
}

/* Coalesce token-rate child updates into one DOM pass per animation frame. */
export function refreshOpenSubagentLive(threadId) {
  if (!threadId) return;
  PENDING_SUBAGENT_REFRESH.add(threadId);
  if (subagentRefreshFrame) return;
  if (typeof requestAnimationFrame === 'function') {
    subagentRefreshFrame = requestAnimationFrame(runSubagentRefreshFrame);
  } else if (typeof setTimeout === 'function') {
    subagentRefreshFrame = setTimeout(runSubagentRefreshFrame, 16);
  } else {
    runSubagentRefreshFrame();
  }
}

const liveInlineViews = new WeakMap(); // container -> incremental DOM state

function applyLiveToolState(pill, tool) {
  const cls = isFinalToolStatus(tool.status) ? toolStateFromStatus(tool.status) : 'running';
  pill.details.classList.remove('is-running', 'is-done', 'is-failed', 'is-cancelled');
  pill.details.classList.add(`is-${cls}`);
  pill.status.textContent = tool.status || cls;
  pill.output.textContent = tool.summary || '';
  if (pill.detailEl) {
    const detail = tool.summary || '';
    pill.detailEl.textContent = shortenToolDetail(detail);
    if (detail) pill.detailEl.title = detail;
    else pill.detailEl.removeAttribute?.('title');
  }
  return cls;
}

export function renderLiveInline(container, live) {
  if (!container) return;
  if (!live || !liveHasContent(live)) {
    liveInlineViews.delete(container);
    container.replaceChildren();
    return;
  }

  let view = liveInlineViews.get(container);
  if (view && view.wrap.parentNode !== container) {
    liveInlineViews.delete(container);
    view = null;
  }
  if (!view) {
    const thoughtWasOpen = Boolean(container.querySelector?.('.thought')?.open);
    container.replaceChildren();
    const wrap = el('div', 'subagent-live-body');
    container.appendChild(wrap);
    view = {
      wrap,
      thought: null,
      thoughtBody: null,
      thoughtText: '',
      thoughtOpen: thoughtWasOpen,
      toolsWrap: null,
      toolEntries: new Map(),
      toolOrder: [],
      md: null,
      mdCache: createStreamMarkdownCache(),
    };
    liveInlineViews.set(container, view);
  }

  if (live.thought) {
    if (!view.thought) {
      const thought = el('details', 'thought');
      thought.open = view.thoughtOpen;
      const summary = el('summary');
      summary.append(el('span', 'chev'), el('span', 'thought-label', 'Thinking…'));
      const body = el('div', 'thought-body');
      thought.append(summary, body);
      view.wrap.insertBefore(thought, view.wrap.firstChild);
      view.thought = thought;
      view.thoughtBody = body;
      view.thoughtText = '';
    }
    if (view.thoughtText !== live.thought) {
      view.thoughtBody.textContent = live.thought;
      view.thoughtText = live.thought;
    }
  } else if (view.thought) {
    view.thoughtOpen = Boolean(view.thought.open);
    view.thought.remove();
    view.thought = null;
    view.thoughtBody = null;
    view.thoughtText = '';
  }

  const tools = Array.isArray(live.tools) ? live.tools : [];
  if (tools.length) {
    if (!view.toolsWrap) {
      const group = el('details', 'tool-group is-running');
      const head = el('summary', 'tool-group-head');
      const label = el('span', 'tool-group-label', 'Working…');
      head.append(svgIcon('pulse', 'ic activity-icon'), label, svgIcon('chevron', 'ic tool-group-chev'));
      const body = el('div', 'tool-group-body');
      group.append(head, body);
      if (view.md) view.wrap.insertBefore(group, view.md);
      else view.wrap.appendChild(group);
      view.toolsWrap = { group, label, body, items: [], runs: [] };
      view.toolEntries = new Map();
      view.toolOrder = [];
    }

    const keys = [];
    let rebuild = false;
    tools.forEach((tool, index) => {
      const key = String(tool?.id || `${tool?.name || 'tool'}:${index}`);
      const name = String(tool?.name || 'tool');
      const previous = view.toolEntries.get(key);
      if (previous && previous.name !== name) rebuild = true;
      keys.push(key);
    });
    const sameOrder = !rebuild && view.toolOrder.every((key, index) => keys[index] === key);
    if (!sameOrder) {
      view.toolsWrap.body.replaceChildren();
      view.toolsWrap.items = [];
      view.toolsWrap.runs = [];
      view.toolEntries = new Map();
      view.toolOrder = [];
    }

    const nextEntries = new Map();
    tools.forEach((tool, index) => {
      const key = String(tool?.id || `${tool?.name || 'tool'}:${index}`);
      const name = String(tool?.name || 'tool');
      const detail = tool?.summary || '';
      let entry = view.toolEntries.get(key) || nextEntries.get(key);
      if (!entry) {
        const pill = createToolPill(name, detail);
        entry = { ...pill, name, detail, state: 'running', wrap: view.toolsWrap };
        appendToolToGroup(view.toolsWrap, entry);
      }
      entry.detail = detail;
      entry.state = applyLiveToolState(entry, tool || {});
      nextEntries.set(key, entry);
    });
    view.toolEntries = nextEntries;
    view.toolOrder = keys;
    syncToolGroupHeader(view.toolsWrap);
  } else if (view.toolsWrap) {
    view.toolsWrap.group.remove();
    view.toolsWrap = null;
    view.toolEntries = new Map();
    view.toolOrder = [];
  }

  if (live.text) {
    if (!view.md) {
      view.md = el('div', 'md');
      view.wrap.appendChild(view.md);
      view.mdCache = createStreamMarkdownCache();
    }
    renderMarkdownIncremental(view.md, live.text, view.mdCache);
  } else if (view.md) {
    view.md.remove();
    view.md = null;
    view.mdCache = createStreamMarkdownCache();
  }
}
