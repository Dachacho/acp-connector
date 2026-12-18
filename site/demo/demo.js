/* ramen demo: the real web UI, replaying a recording of the real server.
   Loaded before js/main.js. It answers the UI's /api calls from fixture.json
   (written by `go run ./e2e/demo`) and fakes the per-thread event streams, so
   nothing runs and nothing leaves the page. Anything typed gets a recorded
   reply from the thread's agent. */
(() => {
  'use strict';

  const fixtureReady = fetch(new URL('fixture.json', document.currentScript.src)).then(r => r.json()).then(prepare);
  const realFetch = window.fetch.bind(window);
  const clone = (v) => JSON.parse(JSON.stringify(v));
  const SITE = 'https://dachacho.github.io/ramen/';

  let fx = null;
  const details = new Map(); // threadId -> thread detail payload
  const logs = new Map(); // threadId -> stream events, as the server's replay buffer
  const sources = new Map(); // threadId -> Set<FakeEventSource>
  let threadList = [];
  let nextId = 1;

  /* Shift every timestamp so the newest thing in the recording happened a few
     minutes ago, whenever the page is opened. */
  function prepare(raw) {
    let newest = 0;
    const scan = (v) => {
      if (Array.isArray(v)) v.forEach(scan);
      else if (v && typeof v === 'object') {
        for (const [k, x] of Object.entries(v)) {
          if (/At$/.test(k) && typeof x === 'number') newest = Math.max(newest, x);
          else scan(x);
        }
      }
    };
    scan(raw.gets);
    const delta = Date.now() - 4 * 60 * 1000 - newest;
    const shift = (v) => {
      if (Array.isArray(v)) v.forEach(shift);
      else if (v && typeof v === 'object') {
        for (const [k, x] of Object.entries(v)) {
          if (/At$/.test(k) && typeof x === 'number') v[k] = x + delta;
          else shift(x);
        }
      }
    };
    shift(raw.gets);
    shift(raw.live);
    fx = raw;
    // Land on the delegation thread unless the URL already names one.
    if (raw.open && !/^#t=/.test(location.hash)) {
      try { history.replaceState(null, '', `#t=${encodeURIComponent(raw.open)}`); } catch { /* ignore */ }
    }
    threadList = clone(raw.gets['/api/threads'].threads);
    for (const [path, body] of Object.entries(raw.gets)) {
      const m = /^\/api\/threads\/([^/?]+)$/.exec(path);
      if (m) details.set(m[1], clone(body));
    }
    return raw;
  }

  const json = (body, status = 200) => new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
  const realOnly = (what) => json({ error: `${what} works in the real app. this demo is a recording, so nothing runs here.` }, 400);

  function findThread(id) {
    return threadList.find(t => t.id === id) || details.get(id)?.thread || null;
  }

  function touch(id, patch) {
    const now = Date.now();
    for (const t of [threadList.find(x => x.id === id), details.get(id)?.thread]) {
      if (t) Object.assign(t, patch, { updatedAt: now });
    }
    const i = threadList.findIndex(t => t.id === id);
    if (i > 0) threadList.unshift(...threadList.splice(i, 1));
  }

  function emit(threadId, event) {
    const log = logs.get(threadId) || [];
    const seq = (log.length ? log[log.length - 1].seq : 0) + 1;
    const ev = { ...event, threadId, seq };
    log.push(ev);
    logs.set(threadId, log);
    for (const es of sources.get(threadId) || []) es._deliver(ev);
  }

  /* Replay the agent's recorded reply into this thread at reading speed. */
  function replay(threadId, providerName, content, messageId) {
    const live = fx.live[providerName] || fx.live.claude;
    const turnId = `turn_demo${nextId++}`;
    const detail = details.get(threadId);
    const base = detail.messages.length ? detail.messages[detail.messages.length - 1].seq : 0;
    const events = live.events.filter(e => e.type !== 'thread_updated');
    let i = 0;
    const step = () => {
      if (i >= events.length) return;
      const e = { ...events[i++], turnId };
      delete e.seq;
      if (e.type === 'user_message') { e.text = content; e.toolId = messageId; }
      if (e.type === 'done') {
        const persisted = live.detail.messages.filter(m => m.role !== 'user').map((m, n) => ({
          ...m,
          id: `msg_demo${nextId++}`,
          threadId,
          seq: base + 2 + n,
          createdAt: Date.now(),
        }));
        detail.messages.push(...persisted);
        touch(threadId, { status: 'idle' });
      }
      emit(threadId, e);
      const delay = e.type === 'text_delta' ? 28 : e.type === 'tool_start' ? 500 : 120;
      setTimeout(step, delay);
    };
    setTimeout(step, 350);
  }

  function newThread(body) {
    const now = Date.now();
    const provider = body.activeProvider || body.provider || 'claude';
    const model = body.activeModel || body.model || fx.live[provider]?.sent?.message?.model || '';
    const thread = {
      id: `thr_demo${nextId++}`,
      title: body.title || 'new thread',
      cwd: body.cwd || `${fx.root}/noodle-timer`,
      activeProvider: provider,
      activeModel: model,
      opencodeSyncedSeq: 0,
      acpSyncedSeq: 0,
      status: 'idle',
      resolved: false,
      createdAt: now,
      updatedAt: now,
      childCount: 0,
    };
    threadList.unshift(thread);
    details.set(thread.id, { thread: clone(thread), messages: [], hasMore: false, children: [], checkpoint: null });
    return thread;
  }

  function sendMessage(id, body) {
    const detail = details.get(id);
    if (!detail) return json({ error: 'thread not found' }, 404);
    const thread = findThread(id);
    const provider = body.provider || body.activeProvider || thread.activeProvider;
    const model = body.model || body.activeModel || thread.activeModel;
    const content = String(body.content || '').trim();
    if (!content) return json({ error: 'empty message' }, 400);
    const seq = detail.messages.length ? detail.messages[detail.messages.length - 1].seq + 1 : 1;
    const message = { id: `msg_demo${nextId++}`, threadId: id, seq, role: 'user', provider, model, content, createdAt: Date.now() };
    detail.messages.push(message);
    const title = thread.title === 'new thread' ? content.slice(0, 60) : thread.title;
    touch(id, { status: 'running', activeProvider: provider, activeModel: model, title });
    replay(id, provider, content, message.id);
    return json({ message, status: 'running', title });
  }

  async function handle(method, path, body) {
    await fixtureReady;
    const url = new URL(path, location.origin);
    const route = url.pathname;
    const key = decodeURIComponent(route + url.search);
    let m;

    if (method === 'GET') {
      if (route === '/api/threads') return json({ threads: threadList.filter(t => !t.parentThreadId) });
      if ((m = /^\/api\/threads\/([^/]+)$/.exec(route))) {
        if (url.searchParams.has('before')) return json({ messages: [], hasMore: false });
        const d = details.get(m[1]);
        return d ? json(d) : json({ error: 'thread not found' }, 404);
      }
      if (key in fx.gets) return json(fx.gets[key]);
      if (route in fx.gets) return json(fx.gets[route]);
      if ((m = /^\/api\/threads\/([^/]+)\/(.+)$/.exec(route))) {
        // Threads made in the demo start clean: nothing to revert or hand off.
        if (m[2] === 'checkpoint') return json({ checkpoint: null });
        if (m[2] === 'handoff') {
          const provider = url.searchParams.get('provider') || '';
          return json({ activeProvider: findThread(m[1])?.activeProvider || provider, provider, handoff: { text: '', mode: 'delta', total: 0, included: 0, dropped: 0, anchorPinned: false, chars: 0, approxTokens: 0 } });
        }
        // Git panels describe the repo, so borrow a recorded thread's view of it.
        const sample = threadList.find(t => fx.gets[`/api/threads/${t.id}/${m[2]}${url.search}`]);
        if (sample) return json(fx.gets[`/api/threads/${sample.id}/${m[2]}${url.search}`]);
        if (m[2] === 'queue') return json({ items: [] });
      }
      if (route === '/api/commands') return json(Object.entries(fx.gets).find(([k]) => k.startsWith('/api/commands'))?.[1] || { commands: [] });
      return json({ error: 'not in the demo' }, 404);
    }

    if (route === '/api/threads' && method === 'POST') return json(newThread(body || {}), 201);
    if ((m = /^\/api\/threads\/([^/]+)\/messages$/.exec(route)) && method === 'POST') return sendMessage(m[1], body || {});
    if ((m = /^\/api\/threads\/([^/]+)$/.exec(route))) {
      if (method === 'PATCH') {
        const patch = {};
        for (const k of ['title', 'activeProvider', 'activeModel', 'resolved']) if (body && k in body) patch[k] = body[k];
        touch(m[1], patch);
        return json(findThread(m[1]));
      }
      if (method === 'DELETE') {
        threadList = threadList.filter(t => t.id !== m[1]);
        details.delete(m[1]);
        return new Response(null, { status: 204 });
      }
    }
    if ((m = /^\/api\/threads\/([^/]+)\/cancel$/.exec(route))) return json({ ok: true });
    if (route === '/api/prefs' && method === 'PATCH') {
      Object.assign(fx.gets['/api/prefs'], body || {});
      return json(fx.gets['/api/prefs']);
    }
    if (route === '/api/pick-folder') return json({ path: `${fx.root}/noodle-timer` });
    if (/\/git\//.test(route)) return realOnly('git');
    if (/\/revert$/.test(route)) return realOnly('revert');
    if (route.startsWith('/api/mobile')) return realOnly('phone access');
    if (route === '/api/open') return realOnly('opening files');
    return json({ ok: true });
  }

  window.fetch = async (input, init = {}) => {
    const raw = typeof input === 'string' ? input : input.url;
    const url = new URL(raw, location.href);
    const path = url.pathname.replace(/^.*?(\/api\/)/, '/api/');
    if (!/\/api\//.test(url.pathname) || url.origin !== location.origin) return realFetch(input, init);
    let body;
    if (init.body) { try { body = JSON.parse(init.body); } catch { body = undefined; } }
    return handle((init.method || 'GET').toUpperCase(), path + url.search, body);
  };

  class FakeEventSource {
    constructor(raw) {
      const url = new URL(raw, location.href);
      const m = /\/api\/threads\/([^/]+)\/events/.exec(url.pathname);
      this.threadId = m ? decodeURIComponent(m[1]) : '';
      this.readyState = 0;
      this.onopen = null;
      this.onmessage = null;
      this.onerror = null;
      const after = Number(url.searchParams.get('after') || 0);
      fixtureReady.then(() => {
        if (this.readyState === 2) return;
        this.readyState = 1;
        if (!sources.has(this.threadId)) sources.set(this.threadId, new Set());
        sources.get(this.threadId).add(this);
        this.onopen?.({ type: 'open' });
        for (const ev of logs.get(this.threadId) || []) if (ev.seq > after) this._deliver(ev);
      });
    }
    _deliver(ev) {
      if (this.readyState !== 1) return;
      this.onmessage?.({ type: 'message', data: JSON.stringify(ev), lastEventId: String(ev.seq) });
    }
    addEventListener() { /* heartbeats only */ }
    removeEventListener() {}
    close() {
      this.readyState = 2;
      sources.get(this.threadId)?.delete(this);
    }
  }
  window.EventSource = FakeEventSource;

  // No service worker or install prompt on the demo page.
  if (navigator.serviceWorker) {
    try { navigator.serviceWorker.register = () => Promise.resolve({}); } catch { /* read-only */ }
  }

  document.addEventListener('DOMContentLoaded', () => {
    const bar = document.createElement('div');
    bar.className = 'demo-bar';
    bar.innerHTML = '<span><b>demo</b><span class="more"> · a recording of the real app. nothing runs, type anything</span></span><a href="' + SITE + '">get ramen →</a>';
    document.body.appendChild(bar);
  });
})();
