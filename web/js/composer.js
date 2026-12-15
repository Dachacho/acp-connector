import { submittedMentions, storeMentions } from './mentions.js';
/* acp-connector web UI — composer module. Native ES module, zero build step. */
import { ATTACHMENT_TYPES, MAX_ATTACHMENTS, MAX_ATTACHMENT_BYTES, discardDraft, dom, el, firstSelection, formatCompact, formatCost, providerLabel, setDraft, state, toast, runtime } from './state.js';
import { api } from './api.js';
import { groupForSelection, modelGroups } from './models.js';
import { normalizeAttachments } from './normalize.js';
import { appendUserMessage, attachmentSrc, beginTurn, finishTurn } from './timeline.js';
import { applyThreadTitle, renderThreads, titleFromResponse } from './sidebar.js';
import { endRunning, isThreadRunning, markThreadRunning, renderThreadMeta, setRunningUI } from './main.js';
import { renderModelPill, rememberRecent } from './model-picker.js';
import { removeQuickReplies } from './questions.js';
import { applyUserMessageEvent, updateQueueFromResponse } from './queue.js';
import { sendDraftMessage } from './draft.js';

/* -------------------------------------------------------------- live turns */

export function autosize() {
  const input = dom.prompt;
  if (!input) return;
  input.style.height = 'auto';
  const next = Math.min(input.scrollHeight || 48, 220);
  input.style.height = `${next}px`;
}

export function revokeAttachmentUrls(attachments) {
  for (const att of attachments || []) {
    if (att && att.url && att.url.startsWith('blob:')) {
      try { URL.revokeObjectURL(att.url); } catch { /* ignore */ }
    }
  }
}

export function clearPendingAttachments({ revoke = true } = {}) {
  const list = state.pendingAttachments;
  state.pendingAttachments = [];
  if (revoke) revokeAttachmentUrls(list);
  renderAttachmentTray();
}

export function fileToAttachment(file) {
  runtime.localAttachmentSeq += 1;
  return {
    id: `att-local-${runtime.localAttachmentSeq}`,
    name: String(file.name || 'image'),
    mimeType: String(file.type || ''),
    file,
    url: URL.createObjectURL(file),
  };
}

export function addFilesToComposer(files) {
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

export function removePendingAttachment(id) {
  const kept = [];
  for (const att of state.pendingAttachments) {
    if (att.id === id) revokeAttachmentUrls([att]);
    else kept.push(att);
  }
  state.pendingAttachments = kept;
  renderAttachmentTray();
  setRunningUI();
}

export function renderAttachmentTray() {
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

export function fileToDataURL(file) {
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => resolve(String(reader.result || ''));
    reader.onerror = () => reject(reader.error || new Error('Could not read image.'));
    reader.readAsDataURL(file);
  });
}

export async function attachmentUploads(attachments) {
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
export function adoptServerAttachments(threadId, messageId, attachments) {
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
    return swap(entry.node);
  }
  return false;
}

export function clearPendingUserEchoes(threadId) {
  state.pendingUserEchoes = state.pendingUserEchoes.filter((entry) => entry.threadId !== threadId);
}

/* Drop the optimistic bubble a queued POST will not persist yet. Matches the
   most recent pending echo so two identical prompts stay in order. */
export function dropPendingUserEcho(threadId, content) {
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

export async function sendMessage({ redirect = false } = {}) {
  const live = state.liveTurns.get(state.currentThreadId);
  const redirectTurnId = redirect && live?.turnId;
  if (redirect && (!redirectTurnId || live.mirrored || state.drafting)) return;
  if (state.drafting) return sendDraftMessage();
  const threadId = state.currentThreadId;
  /* Guard per thread, not globally: another thread streaming must not block us. */
  if (!threadId) return;

  /* If the thread is still hydrating, wait for it so the first message is not wiped. */
  if (state.loadingId === threadId && state.loadPromise) {
    try { await state.loadPromise; } catch { /* handled by selectThread */ }
    if (state.currentThreadId !== threadId) return;
  }

  const content = dom.prompt.value.trim();
  const modelMentions = submittedMentions(content);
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

  if (state.currentThreadId !== threadId) return;
  if (redirect && (!isThreadRunning(threadId) || state.liveTurns.get(threadId)?.turnId !== redirectTurnId)) {
    toast('The turn changed. Your draft is still here.', 'info');
    return;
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
  /* An immediate send consumes the handoff; a queued one still needs it. */
  if (!wasRunning) hideHandoffPreview();
  const optimisticAttachments = pendingAttachments.map(({ id, name, mimeType, url }) => ({ id, name, mimeType, url }));

  dom.prompt.value = '';
  autosize();
  discardDraft(threadId);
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
    if (modelMentions.length) body.modelMentions = modelMentions;
    if (redirect) body.redirectTurnId = redirectTurnId;
    if (uploads.length) body.attachments = uploads;
    const raw = await api(`/api/threads/${encodeURIComponent(threadId)}/messages`, {
      method: 'POST',
      body,
    });
    if (raw?.redirected) {
      revokeAttachmentUrls(pendingAttachments);
      toast('Your instruction runs next.', 'info', 1800);
      return;
    }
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
    /* If we skipped the optimistic bubble because wasRunning was stale (or the
       SSE echo was missed), ensure the persisted user prompt is visible. */
    if (raw?.message?.id && state.currentThreadId === threadId) {
      applyUserMessageEvent(threadId, {
        text: raw.message.content ?? content,
        toolId: String(raw.message.id),
        attachments: persisted,
      });
    }
    revokeAttachmentUrls(pendingAttachments);
    const updatedTitle = titleFromResponse(raw);
    if (updatedTitle) applyThreadTitle(threadId, updatedTitle);
  } catch (err) {
    const stillHere = state.currentThreadId === threadId;
    if (!wasRunning) dropPendingUserEcho(threadId, content);
    if (turn) {
      turn.flow.appendChild(el('div', 'error-note', err.message || 'Could not send message.'));
      finishTurn(turn);
      endRunning(threadId, 'error');
    }
    if (stillHere && !dom.prompt.value) {
      storeMentions(modelMentions);
      dom.prompt.value = content;
      setDraft(threadId, content);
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

export async function cancelTurn() {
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

export function renderContextMeter() {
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
  parts.push('Click for usage');
  meter.title = parts.join(' · ');
}

/* ---------------------------------------------------------- handoff preview */

/* The handoff pill tells the user, before sending, what the selected provider
   will be handed from this thread's history. A steady same-provider thread has
   nothing unseen, so the pill stays hidden. */
let handoffRequest = 0;

export function hideHandoffPreview() {
  handoffRequest++;
  state.handoffPreview = null;
  renderHandoffPreview();
}

export async function refreshHandoffPreview() {
  const threadId = state.currentThreadId;
  const provider = state.selection.provider;
  const token = ++handoffRequest;
  if (!threadId || !provider || state.drafting) {
    state.handoffPreview = null;
    renderHandoffPreview();
    return;
  }
  let data;
  try {
    data = await api(`/api/threads/${encodeURIComponent(threadId)}/handoff?provider=${encodeURIComponent(provider)}`);
  } catch {
    data = null;
  }
  /* Ignore answers for a thread or provider the user already left. */
  if (token !== handoffRequest || state.currentThreadId !== threadId || state.selection.provider !== provider) return;
  state.handoffPreview = data?.handoff ? { ...data.handoff, provider, threadId } : null;
  renderHandoffPreview();
}

export function handoffSummary(h) {
  if (!h || !(h.total > 0) || !h.text) return '';
  const who = providerLabel(h.provider);
  const msgs = (n) => `${n} msg${n === 1 ? '' : 's'}`;
  const parts = [`Handoff → ${who}`, `${msgs(h.included)} (~${formatCompact(h.approxTokens)} tok)`];
  if (h.dropped > 0) parts.push(`${msgs(h.dropped)} dropped`);
  if (h.anchorPinned) parts.push('first prompt kept');
  return parts.join(' · ');
}

export function renderHandoffPreview() {
  const bar = dom.handoffBar;
  if (!bar) return;
  const h = state.handoffPreview;
  const label = handoffSummary(h);
  if (!label || h.threadId !== state.currentThreadId) {
    bar.hidden = true;
    if (dom.handoffText) { dom.handoffText.hidden = true; dom.handoffText.textContent = ''; }
    dom.handoffPill?.setAttribute('aria-expanded', 'false');
    return;
  }
  bar.hidden = false;
  bar.classList.toggle('is-lossy', h.dropped > 0);
  dom.handoffPill.textContent = label;
  if (dom.handoffText && !dom.handoffText.hidden) dom.handoffText.textContent = h.text;
}

export function toggleHandoffText() {
  const text = dom.handoffText;
  const h = state.handoffPreview;
  if (!text || !h) return;
  const open = text.hidden;
  text.hidden = !open;
  text.textContent = open ? h.text : '';
  dom.handoffPill.setAttribute('aria-expanded', String(open));
}
