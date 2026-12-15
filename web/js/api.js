/* acp-connector web UI — api module. Native ES module, zero build step. */
import { TOKEN_KEY, state, writeStored } from './state.js';

export class ApiError extends Error {
  constructor(status, message, payload) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
    this.payload = payload;
  }
}

export function apiHeaders(extra = {}) {
  /** @type {Record<string, string>} */
  const headers = { Accept: 'application/json', ...extra };
  if (state.token) headers.Authorization = `Bearer ${state.token}`;
  return headers;
}

export function persistToken(value) {
  state.token = value || '';
  writeStored(TOKEN_KEY, state.token);
}

export async function readBody(res) {
  if (res.status === 204) return null;
  const type = res.headers.get('content-type') || '';
  const text = await res.text();
  if (!text) return null;
  if (type.includes('json') || /^[[{"]/.test(text.trim())) {
    try { return JSON.parse(text); } catch { return text; }
  }
  return text;
}

let tokenPromptPromise = null;

async function exchangePairingCode(code) {
  try {
    const res = await fetch('/api/mobile/pair/exchange', {
      method: 'POST',
      headers: { Accept: 'application/json', 'Content-Type': 'application/json' },
      cache: 'no-store',
      body: JSON.stringify({ code }),
    });
    if (!res.ok) return '';
    const payload = await readBody(res);
    return typeof payload?.token === 'string' ? payload.token.trim() : '';
  } catch {
    return '';
  }
}

async function promptForToken() {
  const entered = window.prompt('This device isn\'t paired.\nPaste a pairing code from the computer (Mobile access → Pair code), or an API token:');
  if (entered === null) return;
  const value = entered.trim();
  const pairedToken = value ? await exchangePairingCode(value) : '';
  persistToken(pairedToken || value);
}

export async function api(path, options = {}, retried = false) {
  const { method = 'GET', body, headers = {} } = options;
  /** @type {RequestInit} */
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
    if (!retried) {
      if (!state.tokenPrompted) {
        state.tokenPrompted = true;
        tokenPromptPromise = promptForToken();
      }
      if (tokenPromptPromise) {
        await tokenPromptPromise;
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
