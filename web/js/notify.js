/* acp-connector web UI — attention/notification module. Native ES module,
   zero build step. Sounds are synthesized with Web Audio (no assets) and
   desktop notifications are optional, guarded, and only fire while the tab is
   hidden. */
import { NOTIFY_KEY, dom, readStored, state, writeStored } from './state.js';

let audioCtx = null;

export function notificationsEnabled() {
  return readStored(NOTIFY_KEY) !== '0';
}

function audioContext() {
  if (audioCtx) return audioCtx;
  const Ctor = window.AudioContext || window.webkitAudioContext;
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

function desktopNotification(title, body) {
  try {
    if (typeof Notification === 'undefined') return;
    if (Notification.permission !== 'granted') return;
    if (!document.hidden) return;
    new Notification(title, { body, tag: 'acp-connector-question' });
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

/* A new question is only worth interrupting for when it is not already in
   front of the user (the modal covers the focused thread). */
export function notifyQuestion(threadId, pending) {
  const id = String(threadId || '');
  const focused = id === state.currentThreadId && !document.hidden;
  if (focused) return;
  playChime('question');
  const thread = state.threads.find((item) => item.id === id);
  const prompt = pending?.questions?.[0]?.question || 'The agent is waiting for your answer.';
  desktopNotification(thread?.title || 'Thread needs your input', prompt);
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
  const base = state.currentThread?.title ? `${state.currentThread.title} · acp-connector` : 'acp-connector';
  document.title = attentionTitle(base);
}

/* Syncs the settings popover switch with the persisted mute. Kept under its
   historical name: it is the single render path for the notification toggle. */
export function renderNotifyButton() {
  const sw = dom.notifySwitch;
  if (!sw) return;
  const on = notificationsEnabled();
  sw.setAttribute('aria-checked', String(on));
  sw.classList.toggle('is-on', on);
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
