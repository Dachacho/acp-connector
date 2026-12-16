/* acp-connector web UI — queue module. Native ES module, zero build step. */
import { dom, el, svgIcon, state, toast, runtime } from './state.js';
import { api } from './api.js';
import { normalizeAttachments, normalizeQueueState, normalizeQueuedItems } from './normalize.js';
import { appendUserMessage, attachEditButton, isWakeMessage, renderUserAttachments } from './timeline.js';
import { markThreadRunning, setRunningUI } from './main.js';

/* ---------------------------------------------------------------- queue */

export function setQueueState(threadId, raw) {
  if (!threadId) return;
  const next = normalizeQueueState(raw);
  if (next.items.length || next.paused) state.queues.set(threadId, next);
  else state.queues.delete(threadId);
  if (threadId === state.currentThreadId) {
    renderQueueBar();
    setRunningUI();
  }
}

export function updateQueueFromResponse(threadId, raw) {
  if (!raw || typeof raw !== 'object') return;
  const items = normalizeQueuedItems(raw.queue ?? raw.items);
  const paused = Boolean(raw.queuePaused ?? raw.paused);
  setQueueState(threadId, { items, paused });
}

export function applyUserMessageEvent(threadId, event) {
  const text = String(event.text || '');
  const attachments = normalizeAttachments(event.attachments);
  if (!text && !attachments.length) return;
  const messageId = String(event.toolId || '');
  const wake = isWakeMessage(text);
  if (messageId) {
    for (const child of dom.messagesInner.children) {
      if (child.classList?.contains('msg-user') && child.dataset?.messageId === messageId) return;
    }
  }
  if (messageId && threadId === state.currentThreadId && !wake) {
    const previous = dom.messagesInner.querySelector('.msg-edit-btn');
    const article = previous?.parentNode;
    if (article?.classList.contains('is-editing')) {
      article.querySelector('.msg-edit-form')?.remove();
      article.classList.remove('is-editing');
      const body = article.querySelector('.user-body');
      if (body) body.hidden = false;
    }
    previous?.remove();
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
    if (messageId && entry.node && !wake) {
      attachEditButton(entry.node, { id: messageId, content: text, attachments });
    }
    return;
  }
  if (threadId !== state.currentThreadId) return;
  const activeTurnRoot = state.turn && !state.turn.finished && state.turn.root?.parentNode === dom.messagesInner
    ? state.turn.root
    : null;
  const children = [...dom.messagesInner.children];
  const turnIndex = activeTurnRoot ? children.indexOf(activeTurnRoot) : children.length;
  const prevNode = turnIndex > 0 ? children[turnIndex - 1] : null;
  if (prevNode?.classList?.contains('msg-user') && !prevNode.dataset?.messageId
    && typeof prevNode._rawText === 'string' && prevNode._rawText.trim() === text.trim()) {
    if (messageId && prevNode.dataset) prevNode.dataset.messageId = messageId;
    if (attachments.length) {
      const existing = prevNode.querySelector?.('.msg-attachments');
      if (!existing) renderUserAttachments(prevNode, attachments);
    }
    if (messageId && !wake) attachEditButton(prevNode, { id: messageId, content: text, attachments });
    return;
  }
  const node = appendUserMessage(text, false, attachments, activeTurnRoot);
  if (messageId && node?.dataset) node.dataset.messageId = messageId;
  if (messageId && node && !wake) {
    attachEditButton(node, { id: messageId, content: text, attachments });
  }
}

export function queueButton(label, kind, handler) {
  const button = el('button', `queue-btn queue-btn-${kind}`, label);
  button.type = 'button';
  const icon = { edit: 'pencil', remove: 'cross' }[kind];
  if (icon) {
    button.replaceChildren(svgIcon(icon));
    button.title = label + ' queued prompt';
    button.setAttribute('aria-label', button.title);
  }
  if (kind === 'send') button.title = 'Interrupt current turn and send this next';
  button.addEventListener('click', (event) => {
    event.preventDefault();
    event.stopPropagation();
    handler();
  });
  return button;
}

function queueHandle(threadId, list, before, from) {
  const handle = el('button', 'queue-handle', String(from + 1));
  handle.type = 'button';
  handle.title = 'Drag or use ↑ and ↓ to reorder';
  handle.setAttribute('aria-label', `Reorder prompt ${from + 1}. ${handle.title}`);
  async function move(to, keepFocus) {
    if (list._reordering || to === from || to < 0 || to >= before.length) return;
    list._reordering = true;
    const ids = before.slice();
    ids.splice(to, 0, ...ids.splice(from, 1));
    try {
      const raw = await api(`/api/threads/${encodeURIComponent(threadId)}/queue/reorder`, {
        method: 'POST', body: { before, ids },
      });
      // A newer SSE snapshot may already have replaced this list.
      const attached = Boolean(list.parentNode);
      if (attached) setQueueState(threadId, raw);
      if (keepFocus && attached && threadId === state.currentThreadId) {
        dom.queueBar.querySelectorAll('.queue-handle')[to]?.focus();
      }
    } catch (err) {
      toast(err.message || 'Could not reorder queue.', 'error');
      refreshQueue(threadId);
    } finally {
      list._reordering = false;
    }
  }
  handle.addEventListener('keydown', event => {
    if (event.key !== 'ArrowUp' && event.key !== 'ArrowDown') return;
    event.preventDefault();
    event.stopPropagation();
    move(from + (event.key === 'ArrowUp' ? -1 : 1), true);
  });
  let pointer = null;
  let target = from;
  function reset() {
    list.children[from].classList.remove('dragging');
    list.children[target].classList.remove('drop-before', 'drop-after');
    pointer = null;
    target = from;
  }
  handle.addEventListener('pointerdown', event => {
    if (event.button !== 0 || pointer !== null) return;
    pointer = event.pointerId;
    handle.setPointerCapture(pointer);
    list.children[from].classList.add('dragging');
  });
  handle.addEventListener('pointermove', event => {
    if (pointer !== event.pointerId) return;
    const y = event.clientY;
    const bounds = list.getBoundingClientRect();
    if (y < bounds.top + 12) list.scrollTop -= 10;
    if (y > bounds.bottom - 12) list.scrollTop += 10;
    const rows = Array.from(list.children);
    rows[target].classList.remove('drop-before', 'drop-after');
    target = rows.filter((row, i) => {
      const rect = row.getBoundingClientRect();
      return i !== from && y > rect.top + rect.height / 2;
    }).length;
    if (target !== from) rows[target].classList.add(target < from ? 'drop-before' : 'drop-after');
  });
  handle.addEventListener('pointerup', event => {
    if (pointer !== event.pointerId) return;
    const to = target;
    reset();
    move(to, false);
  });
  handle.addEventListener('lostpointercapture', reset);
  return handle;
}

export function queueRow(threadId, item, list, before, index) {
  const row = el('div', 'queue-item');
  if (before.length > 1 && !runtime.queueEditId) row.appendChild(queueHandle(threadId, list, before, index));
  if (runtime.queueEditId === item.id) {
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
        runtime.queueEditId = '';
        renderQueueBar();
        dom.prompt?.focus();
      }
    });
    const actions = el('div', 'queue-actions');
    actions.append(
      queueButton('Save', 'save', save),
      queueButton('Cancel', 'cancel', () => { runtime.queueEditId = ''; renderQueueBar(); }),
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
    queueButton('Steer', 'send', () => queueRequest(threadId, 'send-now', item.id)),
    queueButton('Edit', 'edit', () => { runtime.queueEditId = item.id; renderQueueBar(); }),
    queueButton('Remove', 'remove', () => queueRequest(threadId, 'remove', item.id)),
  );
  row.append(text, actions);
  return row;
}

export function renderQueueBar() {
  const bar = dom.queueBar;
  if (!bar) return;
  const threadId = state.currentThreadId;
  const queue = threadId ? state.queues.get(threadId) : null;
  if (!threadId || !queue || (!queue.items.length && !queue.paused)) {
    bar.hidden = true;
    bar.replaceChildren();
    runtime.queueEditId = '';
    runtime.collapsedQueueId = '';
    return;
  }

  const frag = document.createDocumentFragment();
  const head = el('div', 'queue-head');
  const multiple = queue.items.length > 1;
  if (!multiple) runtime.collapsedQueueId = '';
  const title = el(multiple ? 'button' : 'span', 'queue-title');
  title.append(svgIcon('queue'), el('span', '', 'Queue'), el('span', 'queue-count', queue.items.length));
  if (multiple) {
    title.type = 'button';
    title.appendChild(svgIcon('chevron'));
  }
  head.appendChild(title);
  if (queue.paused) head.appendChild(el('span', 'queue-badge', 'Paused'));
  head.appendChild(el('span', 'queue-spacer'));
  if (queue.paused) {
    head.appendChild(queueButton('Resume', 'resume', () => queueRequest(threadId, 'resume')));
  }
  const clear = queueButton('Clear all', 'clear', () => queueRequest(threadId, 'clear'));
  clear.disabled = queue.items.length === 0;
  head.appendChild(clear);
  frag.appendChild(head);

  if (queue.items.length) {
    const list = el('div', 'queue-list');
    if (multiple) {
      list.id = 'queuedPrompts';
      title.setAttribute('aria-controls', list.id);
      const sync = () => {
        list.hidden = runtime.collapsedQueueId === threadId;
        title.setAttribute('aria-expanded', String(!list.hidden));
      };
      title.addEventListener('click', () => {
        runtime.collapsedQueueId = list.hidden ? '' : threadId;
        sync();
      });
      sync();
    }
    const before = queue.items.map(item => item.id);
    if (!before.includes(runtime.queueEditId)) runtime.queueEditId = '';
    queue.items.forEach((item, index) => list.appendChild(queueRow(threadId, item, list, before, index)));
    frag.appendChild(list);
  } else {
    frag.appendChild(el('p', 'queue-empty', 'Queue paused — no prompts waiting.'));
  }

  bar.replaceChildren(frag);
  bar.hidden = false;
}

export async function queueRequest(threadId, action, qid) {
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

export async function refreshQueue(threadId) {
  try {
    const raw = await api(`/api/threads/${encodeURIComponent(threadId)}/queue`);
    setQueueState(threadId, raw);
  } catch { /* the stream will reconcile */ }
}

export async function saveQueueEdit(threadId, item, value) {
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
    runtime.queueEditId = '';
    setQueueState(threadId, raw);
  } catch (err) {
    toast(err.message || 'Could not edit queued prompt.', 'error');
  }
}
