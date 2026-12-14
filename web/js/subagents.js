/* acp-connector web UI — subagents module. Native ES module, zero build step. */
import { dom, el, isNearBottom, loadingNote, persistedSubCards, scrollToBottom, state, svgIcon } from './state.js';
import { closeThreadStream, openThreadStream } from './streams.js';
import { isFinalToolStatus, liveHasContent, liveTurnFromSnapshot, mergeLiveTurn } from './live.js';
import { mergeActiveTools, pick } from './normalize.js';
import { renderMarkdownInto } from './markdown.js';
import { renderThreads } from './sidebar.js';
import { fetchThreadDetail, isThreadRunning, markThreadRunning, selectThread } from './main.js';
import { renderMessage, flushTextBoundary, createToolPill, toolStateFromStatus } from './timeline.js';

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
  turn.waitNames.replaceChildren();
  for (const sub of running) {
    const button = el('button', 'wait-agent', sub.title);
    button.type = 'button';
    button.addEventListener('click', () => inspectAgent(sub));
    turn.waitNames.appendChild(button);
  }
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
    const card = el('button', 'bar-card is-running');
    card.type = 'button';
    card.addEventListener('click', () => inspectAgent(child));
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
  return '';
}

export async function ensureSubagentDetail(card) {
  if (!card) return;
  const request = ++card.request;

  /* Native ACP subagents live entirely on the parent session: there is no
     child thread to resolve, fetch, or stream. */
  if (card.native) {
    renderSubagentToolList(card);
    return;
  }

  if (!card.childId) {
    card.detail.replaceChildren(loadingNote('Loading delegated thread…'));
    const resolved = await resolveChildThreadId(card.title).catch(() => '');
    if (request !== card.request) return;
    card.childId = resolved;
  }
  if (!card.childId) {
    card.detail.replaceChildren(el('div', 'subagent-hint',
      'This child thread has not been created yet. Reopen the card in a moment.'));
    return;
  }

  const childId = card.childId;
  if (agentPane?.card === card) agentPane.pane.querySelector('.agent-full').hidden = false;
  const running = card.root.classList.contains('is-running');
  if (running) ensureSubagentStream(card);
  if (!running && card.loaded && card.loadedFor === childId) {
    refreshSubagentLive(card);
    return;
  }

  card.detail.replaceChildren(loadingNote('Loading delegated thread…'));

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
    if (agentPane?.card === card) card.body.scrollTop = card.body.scrollHeight;
  } catch (err) {
    if (request !== card.request) return;
    card.detail.replaceChildren(el('div', 'error-note', err.message || 'Could not load the delegated thread.'));
  }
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
  head.appendChild(svgIcon('branch', 'ic agent-icon'));
  head.appendChild(el('span', 'subagent-name', seed.title || 'subagent'));
  const inlineOpen = el('span', 'subagent-open-inline', 'Open →');
  inlineOpen.setAttribute('role', 'button');
  inlineOpen.tabIndex = 0;
  inlineOpen.title = 'Open in split view';
  inlineOpen.hidden = native;
  head.appendChild(inlineOpen);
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
    inlineOpen,
    childId: String(seed.childThreadId || ''),
    lastText: '',
    title: String(seed.title || ''),
    native,
    tools: mergeActiveTools([], seed.tools, seed.subagentTool),
    request: 0,
    loaded: false,
    loadedFor: '',
  };

  const open = (clickEvent) => {
    clickEvent.preventDefault();
    clickEvent.stopPropagation();
    openSubagentChat(card);
  };
  // Keep the disclosure arrow for inline details, even after the task ends.
  chevron.addEventListener('click', (event) => {
    event.stopPropagation();
    if (agentPane?.card === card) closeAgentPane();
  });
  head.addEventListener('click', open);
  inlineOpen.addEventListener('click', open);
  inlineOpen.addEventListener('keydown', (keyEvent) => {
    if (keyEvent.key === 'Enter' || keyEvent.key === ' ') open(keyEvent);
  });
  root.addEventListener('toggle', () => {
    if (root.open) {
      ensureSubagentDetail(card);
    } else if (agentPane?.card !== card) {
      card.request++;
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
  card.root.title = 'Open subagent in split view';

  const text = String(event.summary || event.text || event.error || '');
  if (text && text !== card.lastText) {
    renderMarkdownInto(card.summary, text);
    card.lastText = text;
  }
  if (inspected === card) {
    agentPane.title.textContent = card.title;
    agentPane.status.textContent = card.badge.textContent;
    if (statusClass === 'running' && !card.native && childId && !state.subagentStreams.has(childId)) {
      ensureSubagentDetail(card);
    }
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
    if ((card.root.open || agentPane?.card === card) && !card.native) ensureSubagentDetail(card);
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
  card.root.classList.remove('is-inspected');
  card.root.appendChild(card.body);
  pane.remove();
  closeSubagentStream(card.childId);
}

export function openSubagentChat(card) {
  if (!card || agentPane?.card === card) return;
  closeAgentPane();
  const pane = el('aside', 'agent-pane');
  pane.setAttribute('aria-label', 'Subagent activity');
  const head = el('div', 'agent-pane-head');
  const title = el('span', 'subagent-name', card.title || 'Subagent');
  const status = el('span', 'subagent-badge', card.badge.textContent);
  const close = el('button', 'agent-close', '×');
  close.type = 'button';
  close.setAttribute('aria-label', 'Close subagent view');
  close.addEventListener('click', closeAgentPane);
  head.append(svgIcon('branch', 'ic agent-icon'), title, status);
  if (!card.native) {
    const full = el('button', 'agent-full', 'Full chat');
    full.type = 'button';
    full.hidden = !card.childId;
    full.addEventListener('click', () => selectThread(card.childId));
    head.appendChild(full);
  }
  head.appendChild(close);
  agentPane = { pane, card, title, status };
  card.root.open = false;
  card.root.classList.add('is-inspected');
  pane.append(head, card.body);
  dom.app.appendChild(pane);
  ensureSubagentDetail(card);
}

export function finishAgentPane(threadId, status) {
  if (agentPane?.card.childId !== threadId) return;
  applySubagentCardState(agentPane.card, { status });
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
  closeAgentPane();
  for (const childId of [...state.subagentStreams]) closeSubagentStream(childId);
}

export function refreshSubagentLive(card) {
  if (!card?.liveWrap) return;
  const live = card.childId ? state.liveTurns.get(card.childId) : null;
  const box = card.body;
  const follow = box.scrollHeight - box.scrollTop - box.clientHeight < 80;
  renderLiveInline(card.liveWrap, live);
  if (follow && agentPane?.card === card) box.scrollTop = box.scrollHeight;
}

const PENDING_SUBAGENT_REFRESH = new Set();

let subagentRefreshFrame = 0;

function flushOpenSubagentLive(threadId) {
  if (agentPane?.card.childId === threadId) refreshSubagentLive(agentPane.card);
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

export function renderLiveInline(container, live) {
  const previousThought = container.querySelector?.('.thought');
  const thoughtWasOpen = Boolean(previousThought?.open);
  container.replaceChildren();
  if (!live || !liveHasContent(live)) return;
  const wrap = el('div', 'subagent-live-body');

  if (live.thought) {
    const thought = el('details', 'thought');
    thought.open = thoughtWasOpen;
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
