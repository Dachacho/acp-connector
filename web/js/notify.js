/* acp-connector web UI — attention/notification module. Native ES module,
   zero build step. Sounds are synthesized with Web Audio (no assets) and
   desktop notifications are optional, guarded, and only fire while the tab is
   hidden. */
import { NOTIFY_KEY, REPLY_FONT_KEY, dom, readStored, state, writeStored } from './state.js';

let audioCtx = null;

export function notificationsEnabled() {
  return readStored(NOTIFY_KEY) !== '0';
}

function audioContext() {
  if (audioCtx) return audioCtx;
  const Ctor = window.AudioContext || /** @type {any} */ (window).webkitAudioContext;
  if (!Ctor) return null;
  try { audioCtx = new Ctor(); } catch { return null; }
  return audioCtx;
}

/* Browsers suspend audio until a user gesture; resume on the first one. */
export function installAudioUnlock() {
  if (typeof document?.addEventListener !== 'function') return;
  const unlock = () => {
    const ctx = audioContext();
    if (ctx && ctx.state === 'suspended') {
      try { ctx.resume(); } catch { /* ignore */ }
    }
  };
  document.addEventListener('pointerdown', unlock, { once: true });
  document.addEventListener('keydown', unlock, { once: true });
}

/* Two soft sine notes: rising for a question, falling for a finished turn. */
export function playChime(kind = 'question') {
  if (!notificationsEnabled()) return;
  const ctx = audioContext();
  if (!ctx) return;
  try {
    if (ctx.state === 'suspended') ctx.resume();
    const notes = kind === 'done' ? [880, 587.33] : [587.33, 880];
    const now = ctx.currentTime + 0.01;
    notes.forEach((freq, index) => {
      const start = now + index * 0.13;
      const osc = ctx.createOscillator();
      const gain = ctx.createGain();
      osc.type = 'sine';
      osc.frequency.setValueAtTime(freq, start);
      gain.gain.setValueAtTime(0.0001, start);
      gain.gain.exponentialRampToValueAtTime(0.09, start + 0.02);
      gain.gain.exponentialRampToValueAtTime(0.0001, start + 0.3);
      osc.connect(gain);
      gain.connect(ctx.destination);
      osc.start(start);
      osc.stop(start + 0.32);
    });
  } catch { /* audio is best effort */ }
}

function desktopNotification(title, body, tag = 'acp-connector-question') {
  try {
    if (typeof Notification === 'undefined') return;
    if (Notification.permission !== 'granted') return;
    if (!document.hidden) return;
    new Notification(title, { body, tag });
  } catch { /* notifications are best effort */ }
}

export function requestNotificationPermission() {
  try {
    if (typeof Notification === 'undefined') return;
    if (Notification.permission !== 'default') return;
    const result = Notification.requestPermission();
    if (result && typeof result.catch === 'function') result.catch(() => {});
  } catch { /* ignore */ }
}

/* True when threadId belongs to a subagent (delegated or mirrored child). */
export function isSubagentThread(threadId) {
  const id = String(threadId || '');
  if (!id) return false;
  if (state.subagentStreams?.has(id)) return true;
  if (state.currentThread?.id === id && Boolean(state.currentThread.parentId)) return true;
  const listed = (state.threads || []).find((item) => item.id === id);
  if (listed?.parentId) return true;
  if ((state.currentChildren || []).some((child) => child?.id === id)) return true;
  if (state.subagentChildren) {
    for (const children of state.subagentChildren.values()) {
      for (const childId of children.values()) {
        if (childId === id) return true;
      }
    }
  }
  if (state.liveTurns) {
    for (const live of state.liveTurns.values()) {
      if ((live?.subs || []).some((sub) => sub?.childThreadId === id)) return true;
    }
  }
  return false;
}

/* True when a thread has queued follow-up prompts that will auto-dispatch next. */
export function hasPendingQueuedWork(threadId) {
  const id = String(threadId || '');
  if (!id) return false;
  const queue = state.queues?.get(id);
  return Boolean(queue && !queue.paused && Array.isArray(queue.items) && queue.items.length > 0);
}

/* A new question is only worth interrupting for when it belongs to a top-level
   main chat and is not already in front of the user. */
export function notifyQuestion(threadId, pending) {
  const id = String(threadId || '');
  if (!id || !notificationsEnabled() || isSubagentThread(id)) return false;
  const focused = id === state.currentThreadId && !document.hidden;
  if (focused) return false;
  playChime('question');
  const thread = state.threads.find((item) => item.id === id);
  const prompt = pending?.questions?.[0]?.question || 'The agent is waiting for your answer.';
  desktopNotification(thread?.title || 'Thread needs your input', prompt);
  return true;
}

/* A finished turn is only worth interrupting for when it belongs to a top-level
   main chat and the user is not already looking at that thread: the tab is
   hidden, or another thread is in front. */
export function shouldNotifyTurn(threadId, opts) {
  const id = String(threadId || '');
  if (!id) return false;
  if (isSubagentThread(id)) return false;
  const hidden = opts && opts.hidden !== undefined ? Boolean(opts.hidden) : Boolean(document.hidden);
  const currentId = opts && opts.currentId !== undefined
    ? String(opts.currentId || '')
    : String(state.currentThreadId || '');
  return hidden || id !== currentId;
}

export function notifyTurnFinished(threadId, status = 'done', detail = '') {
  try {
    if (!notificationsEnabled()) return false;
    if (status === 'cancelled') return false;
    if (status !== 'error' && hasPendingQueuedWork(threadId)) return false;
    if (!shouldNotifyTurn(threadId)) return false;
    const failed = status === 'error';
    try { playChime(failed ? 'question' : 'done'); } catch { /* audio is best effort */ }
    const id = String(threadId || '');
    const thread = (state.threads || []).find((item) => item.id === id);
    const body = String(detail || '').trim() || thread?.title
      || (failed ? 'A turn failed.' : 'A turn finished.');
    desktopNotification(failed ? 'Turn failed' : 'Turn finished', body, 'acp-connector-turn');
    return true;
  } catch { return false; }
}

export function pendingAttentionCount() {
  return state.pendingQuestions.size;
}

export function attentionTitle(base) {
  const count = pendingAttentionCount();
  return count ? `(${count}) ${base}` : base;
}

/* Single source of truth for document.title: keeps the pending-question count
   in front of whatever base the current view would show. */
export function refreshAttention() {
  const base = state.currentThread?.title ? `${state.currentThread.title} · ramen` : 'ramen';
  document.title = attentionTitle(base);
}

export function renderStatusTrigger(connection = dom.settingsConnText?.textContent || 'Connecting…') {
  const btn = dom.settingsBtn;
  if (!btn) return;
  const on = notificationsEnabled();
  btn.classList.toggle('is-muted', !on);
  btn.title = `Notifications ${on ? 'on' : 'muted'} · Connection: ${connection}`;
  btn.setAttribute('aria-label', btn.title);
}

export function renderNotifyButton() {
  renderStatusTrigger();
  const sw = dom.notifySwitch;
  if (!sw) return;
  const on = notificationsEnabled();
  sw.setAttribute('aria-checked', String(on));
  sw.classList.toggle('is-on', on);
}

/* Replies and prompts use the sans prose font by default; this preference
   switches them to the mono UI font (style.css: :root[data-reply-font]). */
export function monoReplies() {
  return readStored(REPLY_FONT_KEY) === 'mono';
}

export function applyReplyFont() {
  const root = typeof document !== 'undefined' ? document.documentElement : null;
  if (root) {
    if (monoReplies()) root.setAttribute('data-reply-font', 'mono');
    else root.removeAttribute('data-reply-font');
  }
  const sw = dom.replyFontSwitch;
  if (!sw) return;
  const on = monoReplies();
  sw.setAttribute('aria-checked', String(on));
  sw.classList.toggle('is-on', on);
}

export function toggleReplyFont() {
  writeStored(REPLY_FONT_KEY, monoReplies() ? '' : 'mono');
  applyReplyFont();
}

export function closeSettingsPop() {
  if (!dom.settingsPop || dom.settingsPop.hidden) return;
  dom.settingsPop.hidden = true;
  dom.settingsBtn?.setAttribute('aria-expanded', 'false');
}

export function toggleSettingsPop() {
  if (!dom.settingsPop) return;
  const opening = dom.settingsPop.hidden;
  dom.settingsPop.hidden = !opening;
  dom.settingsBtn?.setAttribute('aria-expanded', String(opening));
}

export function toggleNotifications() {
  const next = !notificationsEnabled();
  /* Empty value = default on, so only the "off" state is persisted. */
  writeStored(NOTIFY_KEY, next ? '' : '0');
  if (next) {
    playChime('question');
    requestNotificationPermission();
  }
  renderNotifyButton();
}
