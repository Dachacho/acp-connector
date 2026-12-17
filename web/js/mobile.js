/* ramen web UI — mobile pairing / remote access module.
   Native ES module, zero build step. */
import { api, persistToken, readBody } from './api.js';
import { dom, toast } from './state.js';

/**
 * @typedef {{ installed?: boolean, running?: boolean, dnsName?: string, error?: string }} TailscaleStatus
 * @typedef {{ available?: boolean, ip?: string }} LanStatus
 * @typedef {{ code?: string, pairUrl?: string, qrSvg?: string, expiresAt?: string | number }} PairingStatus
 * @typedef {{
 *   enabled?: boolean,
 *   mode?: string,
 *   url?: string,
 *   error?: string,
 *   tailscale?: TailscaleStatus,
 *   lan?: LanStatus,
 *   pairing?: PairingStatus | null,
 * }} MobileStatus
 */

const LAN_WARNING_TEXT = 'LAN mode is unencrypted: use it only on a network you trust. Tailscale mode is encrypted.';

let lastMobileStatus = /** @type {MobileStatus | null} */ (null);
let mobileBusy = false;
let mobileLanWarningNode = /** @type {any} */ (null);

function setMobileBusy(busy) {
  mobileBusy = Boolean(busy);
  const sw = mobileById('mobileEnableSwitch');
  if (sw) {
    sw.disabled = mobileBusy;
    sw.setAttribute?.('aria-busy', String(mobileBusy));
  }
  const tsNode = mobileById('mobileModeTailscale');
  const lanNode = mobileById('mobileModeLan');
  if (mobileBusy) {
    if (tsNode) tsNode.disabled = true;
    if (lanNode) lanNode.disabled = true;
  } else if (lastMobileStatus) {
    const tsInfo = lastMobileStatus.tailscale || {};
    const lanInfo = lastMobileStatus.lan || {};
    const tsAvailable = tsInfo.installed === undefined && tsInfo.running === undefined
      ? true
      : Boolean(tsInfo.installed && tsInfo.running);
    const lanAvailable = lanInfo.available === undefined ? true : Boolean(lanInfo.available);
    if (tsNode) tsNode.disabled = !tsAvailable;
    if (lanNode) lanNode.disabled = !lanAvailable;
  }
}

export function getMobileCopyUrl() {
  const pairUrl = String(lastMobileStatus?.pairing?.pairUrl || '').trim();
  if (pairUrl) return pairUrl;
  return String(lastMobileStatus?.url || '').trim();
}

/**
 * @param {string} id
 * @returns {any}
 */
function mobileById(id) {
  try {
    return typeof document !== 'undefined' && document
      ? document.getElementById(id)
      : null;
  } catch {
    return null;
  }
}

function mobileSafeError(error) {
  if (typeof error === 'string') return error;
  return error?.message || 'Request failed';
}

function mobileShowError(error) {
  const message = mobileSafeError(error);
  const hint = mobileById('mobileHint');
  if (hint) {
    hint.textContent = message;
    hint.classList?.toggle('is-error', true);
  }
  try {
    if (dom?.toasts) toast(message, 'error');
  } catch { /* toast is best effort */ }
}

/* Read one key from a #a=1&b=2 style hash. */
function parseHashParam(hash, key) {
  const raw = String(hash || '').replace(/^#/, '');
  if (!raw) return '';
  for (const part of raw.split('&')) {
    const eq = part.indexOf('=');
    if (eq <= 0) continue;
    if (part.slice(0, eq) !== key) continue;
    const value = part.slice(eq + 1).trim();
    if (!value) return '';
    try { return decodeURIComponent(value).trim(); } catch { return value; }
  }
  return '';
}

/* Parse #pair=<code> (or any hash with an &pair=<code> fragment). */
export function parsePairHash(hash) {
  return parseHashParam(hash, 'pair');
}

/* Parse #token=<api token>: the link the daemon prints on startup. */
export function parseTokenHash(hash) {
  return parseHashParam(hash, 'token');
}

/* Consume a #token=<token> or #pair=<code> link before the app boots and exchange it for a
   bearer token. The hash is removed immediately so a refresh/reload cannot
   replay the single-use code. */
export async function handleInitialPairing() {
  const loc = typeof window !== 'undefined' ? window.location : null;
  const token = parseTokenHash(loc?.hash || '');
  const code = token ? '' : parsePairHash(loc?.hash || '');
  if (!token && !code) return { paired: false, error: '' };

  try {
    const target = (loc?.pathname || '') + (loc?.search || '');
    const repo = typeof history !== 'undefined' ? history : window.history;
    repo.replaceState(null, '', target);
  } catch { /* history is best effort */ }

  if (token) {
    persistToken(token);
    return { paired: true };
  }

  try {
    const res = await fetch('/api/mobile/pair/exchange', {
      method: 'POST',
      headers: { Accept: 'application/json', 'Content-Type': 'application/json' },
      cache: 'no-store',
      body: JSON.stringify({ code }),
    });
    const payload = await readBody(res);
    if (!res.ok) {
      const message = typeof payload === 'string'
        ? payload
        : payload?.error || payload?.message || `${res.status} ${res.statusText}`;
      return { paired: false, error: message || 'Pairing failed.' };
    }
    const token = typeof payload?.token === 'string' ? payload.token.trim() : '';
    if (!token) return { paired: false, error: 'Pairing failed — no token returned.' };
    persistToken(token);
    return { paired: true };
  } catch (error) {
    return { paired: false, error: mobileSafeError(error) };
  }
}

/* PWA registration is progressive enhancement only; failures are silent. */
export function registerServiceWorker() {
  try {
    if (typeof navigator === 'undefined' || !('serviceWorker' in navigator)) return;
    if (!navigator.serviceWorker?.register) return;
    const result = navigator.serviceWorker.register('/sw.js');
    if (result && typeof result.catch === 'function') result.catch(() => {});
  } catch { /* ignore */ }
}

/* iOS Safari shrinks the visual viewport when the on-screen keyboard opens.
   Mirror its live height into --vvh so fixed composers stay above the keys. */
export function initMobileViewport() {
  const vv = typeof window !== 'undefined' ? window.visualViewport : null;
  if (!vv || typeof vv.addEventListener !== 'function') return;
  const apply = () => {
    const root = typeof document !== 'undefined' ? document.documentElement : null;
    if (!root?.style?.setProperty) return;
    root.style.setProperty('--vvh', `${Math.round(vv.height)}px`);
  };
  apply();
  vv.addEventListener('resize', apply);
  vv.addEventListener('scroll', apply);
}

function mobileRenderQr(box, markup) {
  if (!box) return;
  const raw = String(markup || '').trim();
  if (typeof box.replaceChildren === 'function') box.replaceChildren();
  else box.textContent = '';
  if (!raw) return;

  const Parser = typeof DOMParser !== 'undefined' ? DOMParser : null;
  if (Parser) {
    try {
      const parsed = new Parser().parseFromString(raw, 'image/svg+xml');
      const svg = parsed?.documentElement;
      const errors = typeof parsed?.getElementsByTagName === 'function'
        ? parsed.getElementsByTagName('parsererror')
        : null;
      const failed = Boolean(errors && errors.length);
      if (svg && String(svg.tagName || '').toLowerCase() === 'svg' && !failed) {
        const node = typeof document.importNode === 'function'
          ? document.importNode(svg, true)
          : svg;
        if (typeof box.appendChild === 'function') box.appendChild(node);
        return;
      }
    } catch { /* fall through to text fallback */ }
  }
  /* Node VM / non-DOM environments cannot parse SVG; keep the markup visible. */
  box.textContent = raw;
}

function mobileFormatExpiry(value) {
  if (value === undefined || value === null || value === '') return '';
  let ms = NaN;
  if (typeof value === 'number') {
    ms = value < 1e12 ? value * 1000 : value;
  } else {
    const text = String(value);
    const numeric = Number(text);
    if (text !== '' && Number.isFinite(numeric)) {
      ms = numeric < 1e12 ? numeric * 1000 : numeric;
    } else {
      ms = Date.parse(text);
    }
  }
  if (!Number.isFinite(ms)) return String(value);
  if (ms <= Date.now()) return 'expired';
  try {
    return new Date(ms).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
  } catch {
    return new Date(ms).toISOString();
  }
}

function ensureMobileLanWarning() {
  let note = mobileById('mobileLanWarning') || mobileLanWarningNode;
  if (note) {
    mobileLanWarningNode = note;
    return note;
  }
  if (typeof document === 'undefined' || !document?.createElement) return null;
  const hint = mobileById('mobileHint');
  note = document.createElement('p');
  note.id = 'mobileLanWarning';
  note.className = 'mobile-install-tip';
  note.setAttribute('role', 'note');
  note.hidden = true;
  note.textContent = LAN_WARNING_TEXT;
  const parent = hint?.parentNode || hint?.parentElement;
  if (parent) {
    if (typeof hint.insertAdjacentElement === 'function') {
      hint.insertAdjacentElement('afterend', note);
    } else if (typeof parent.insertBefore === 'function') {
      parent.insertBefore(note, hint.nextSibling || null);
    } else if (typeof parent.appendChild === 'function') {
      parent.appendChild(note);
    }
  }
  mobileLanWarningNode = note;
  return note;
}

function mobileSetModeControl(node, selected, available) {
  if (!node) return;
  if ('checked' in node) node.checked = selected;
  node.disabled = !available;
  node.classList?.toggle('is-active', selected);
  node.setAttribute?.('aria-pressed', String(selected));
  node.setAttribute?.('aria-checked', String(selected));
}

/** @param {MobileStatus} status */
export function renderMobileModal(status) {
  const s = status && typeof status === 'object' ? status : {};
  lastMobileStatus = s;
  const enabled = Boolean(s.enabled);
  const mode = s.mode === 'tailscale' || s.mode === 'lan'
    ? s.mode
    : (s.mode === 'off' || !enabled ? 'off' : 'tailscale');

  const pill = mobileById('mobileStatusPill');
  if (pill) {
    pill.textContent = enabled
      ? (mode === 'lan' ? 'LAN' : 'Tailscale')
      : 'Off';
    pill.dataset.mode = mode;
    pill.classList?.toggle('is-on', enabled);
    pill.classList?.toggle('is-off', !enabled);
    pill.classList?.toggle('is-error', Boolean(s.error));
    pill.title = s.error ? String(s.error) : String(s.url || '');
  }

  const sw = mobileById('mobileEnableSwitch');
  if (sw) {
    sw.setAttribute('aria-checked', String(enabled));
    sw.classList?.toggle('is-on', enabled);
    sw.classList?.toggle('is-off', !enabled);
  }

  const installTip = mobileById('mobileInstallTip');
  if (installTip) {
    if (enabled && mode === 'lan') {
      installTip.textContent = 'Scan with your phone camera to open in the browser. For an installable app, use Tailscale mode.';
    } else if (enabled && mode === 'tailscale') {
      installTip.textContent = 'Scan with your phone camera, then tap Share → Add to Home Screen.';
    } else {
      installTip.textContent = 'Enable mobile access to pair your phone.';
    }
  }

  const tsInfo = s.tailscale || {};
  const lanInfo = s.lan || {};
  const tsAvailable = tsInfo.installed === undefined && tsInfo.running === undefined
    ? true
    : Boolean(tsInfo.installed && tsInfo.running);
  const lanAvailable = lanInfo.available === undefined ? true : Boolean(lanInfo.available);

  const tsNode = mobileById('mobileModeTailscale');
  mobileSetModeControl(tsNode, mode === 'tailscale', tsAvailable);
  const lanNode = mobileById('mobileModeLan');
  mobileSetModeControl(lanNode, mode === 'lan', lanAvailable);

  const hint = mobileById('mobileHint');
  if (hint) {
    let text = '';
    let isError = false;
    if (s.error) {
      text = String(s.error);
      isError = true;
    } else if (mode === 'tailscale') {
      if (tsInfo.error) {
        text = String(tsInfo.error);
        isError = true;
      } else if (!tsAvailable) {
        text = !tsInfo.installed
          ? 'Tailscale is not installed on this machine.'
          : 'Tailscale is not connected.';
        isError = true;
      } else {
        text = tsInfo.dnsName ? `Tailscale: ${tsInfo.dnsName}` : 'Connected over Tailscale.';
      }
    } else if (mode === 'lan') {
      if (!lanAvailable) {
        text = 'LAN access is unavailable.';
        isError = true;
      } else {
        text = lanInfo.ip ? `LAN: ${lanInfo.ip}` : 'Connected over local network.';
      }
    } else {
      text = 'Mobile access is off.';
    }
    hint.textContent = text;
    hint.classList?.toggle('is-error', isError);
  }

  const signOutRow = mobileById('mobileSignOutRow');
  if (signOutRow) signOutRow.hidden = !s.enabled;

  const lanWarning = ensureMobileLanWarning();
  if (lanWarning) {
    lanWarning.hidden = mode !== 'lan';
    lanWarning.textContent = LAN_WARNING_TEXT;
  }

  const pairing = s.pairing && typeof s.pairing === 'object' ? s.pairing : null;
  const qrCard = mobileById('mobileQrCard');
  if (qrCard) qrCard.hidden = !pairing;

  const qrBox = mobileById('mobileQrBox');
  if (qrBox) mobileRenderQr(qrBox, pairing?.qrSvg || '');

  const pairCode = mobileById('mobilePairCode');
  if (pairCode) {
    const code = pairing?.code ? String(pairing.code).trim() : '';
    pairCode.textContent = code;
  }

  const urlText = mobileById('mobileUrlText');
  if (urlText) {
    const url = String(s.url || pairing?.pairUrl || '').trim();
    urlText.textContent = url;
    const urlRow = urlText.parentElement;
    if (urlRow && urlRow.classList?.contains('mobile-url-row')) {
      urlRow.hidden = !url;
    }
  }

  const expiry = mobileById('mobileExpiry');
  if (expiry) {
    const formatted = pairing ? mobileFormatExpiry(pairing.expiresAt) : '';
    if (formatted === 'expired') {
      expiry.textContent = 'Pairing code expired';
    } else if (formatted) {
      expiry.textContent = `Expires ${formatted}`;
    } else {
      expiry.textContent = '';
    }
  }
}

export async function refreshMobileStatus() {
  try {
    const status = await api('/api/mobile/status');
    if (status && typeof status === 'object') renderMobileModal(status);
    return status;
  } catch (error) {
    mobileShowError(error);
    return null;
  }
}

export function openMobileModal() {
  const modal = mobileById('mobileModal');
  if (modal) {
    modal.hidden = false;
    modal.classList?.add('is-open');
    modal.setAttribute('aria-hidden', 'false');
  }
  return refreshMobileStatus();
}

export function closeMobileModal() {
  const modal = mobileById('mobileModal');
  if (!modal) return;
  modal.hidden = true;
  modal.classList?.remove('is-open');
  modal.setAttribute('aria-hidden', 'true');
}

export async function enableMobileMode(mode) {
  const selected = mode === 'lan' ? 'lan' : (mode === 'tailscale' ? 'tailscale' : '');
  if (!selected || mobileBusy) return null;
  setMobileBusy(true);
  try {
    const status = await api('/api/mobile/enable', {
      method: 'POST',
      body: { mode: selected },
    });
    if (status && typeof status === 'object') renderMobileModal(status);
    return status;
  } catch (error) {
    mobileShowError(error);
    return null;
  } finally {
    setMobileBusy(false);
  }
}

export async function disableMobileMode() {
  if (mobileBusy) return null;
  setMobileBusy(true);
  try {
    const status = await api('/api/mobile/disable', {
      method: 'POST',
      body: {},
    });
    if (status && typeof status === 'object') renderMobileModal(status);
    return status;
  } catch (error) {
    mobileShowError(error);
    return null;
  } finally {
    setMobileBusy(false);
  }
}

export async function signOutMobileDevices() {
  if (typeof window !== 'undefined' && typeof window.confirm === 'function'
    && !window.confirm('Sign out every paired phone? They will need a new pair code.')) return false;
  try {
    await api('/api/mobile/token/rotate', { method: 'POST', body: {} });
    toast('Signed out all paired devices.');
    await refreshMobileStatus();
    return true;
  } catch (error) {
    mobileShowError(error);
    return false;
  }
}

export async function refreshPairingCode() {
  try {
    const pairing = await api('/api/mobile/pair', {
      method: 'POST',
      body: {},
    });
    if (pairing && typeof pairing === 'object') {
      const next = { ...(lastMobileStatus || {}), pairing };
      renderMobileModal(next);
    }
    return pairing;
  } catch (error) {
    mobileShowError(error);
    return null;
  }
}

function mobileOn(node, type, handler) {
  if (!node || typeof node.addEventListener !== 'function') return;
  if (!node.__mobileBound) node.__mobileBound = {};
  if (node.__mobileBound[type]) return;
  node.__mobileBound[type] = true;
  node.addEventListener(type, handler);
}

export function bindMobileModal() {
  const modal = mobileById('mobileModal');
  if (modal) {
    mobileOn(modal, 'click', (event) => {
      if (event?.target === modal) closeMobileModal();
    });
  }

  for (const id of ['mobileModalClose', 'mobileCloseBtn', 'mobileModalCloseBtn']) {
    const closeBtn = mobileById(id);
    if (closeBtn) mobileOn(closeBtn, 'click', () => closeMobileModal());
  }
  try {
    for (const closeBtn of document.querySelectorAll?.('[data-mobile-close]') || []) {
      mobileOn(closeBtn, 'click', () => closeMobileModal());
    }
    for (const pairBtn of document.querySelectorAll?.('[data-mobile-pair]') || []) {
      mobileOn(pairBtn, 'click', () => refreshPairingCode());
    }
  } catch { /* querySelectorAll is optional */ }

  const sw = mobileById('mobileEnableSwitch');
  if (sw) {
    mobileOn(sw, 'click', () => {
      const current = lastMobileStatus || {};
      if (current.enabled) {
        disableMobileMode();
        return;
      }
      const preferred = current.mode === 'lan' || current.mode === 'tailscale'
        ? current.mode
        : (current.lan?.available && !current.tailscale?.running ? 'lan' : 'tailscale');
      enableMobileMode(preferred);
    });
  }

  const tsNode = mobileById('mobileModeTailscale');
  if (tsNode) mobileOn(tsNode, 'click', () => enableMobileMode('tailscale'));
  const lanNode = mobileById('mobileModeLan');
  if (lanNode) mobileOn(lanNode, 'click', () => enableMobileMode('lan'));

  for (const id of ['mobileRefreshBtn', 'mobileRefreshPairing', 'mobileNewPairBtn', 'mobilePairRefresh', 'mobileRefreshPair']) {
    const pairBtn = mobileById(id);
    if (pairBtn) mobileOn(pairBtn, 'click', () => refreshPairingCode());
  }

  const signOutBtn = mobileById('mobileSignOutBtn');
  if (signOutBtn) mobileOn(signOutBtn, 'click', () => signOutMobileDevices());

  const retryBtn = mobileById('mobileRetryBtn');
  if (retryBtn) mobileOn(retryBtn, 'click', () => refreshMobileStatus());
}
