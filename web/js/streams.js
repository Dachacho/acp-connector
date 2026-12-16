/* acp-connector web UI — streams module. Native ES module, zero build step. */
import { OFFSET_GAP_RESYNCS, RESYNC_MIN_MS, STREAM_RESUME_STALE_MS, STREAM_RETRY_MAX_MS, STREAM_RETRY_MS, STREAM_STALE_MS, STREAM_TYPES, isNearBottom, state, friendlyError } from './state.js';
import { disposeTurn, finishTurn, patchLiveTurn, seedLiveTurn } from './timeline.js';
import { finishAgentPane, refreshOpenSubagentLive, runningSubagentsFor } from './subagents.js';
import { renderThreads, setConn } from './sidebar.js';
import { handleQuestionEvent, renderQuestionModal } from './questions.js';
import { renderContextMeter } from './composer.js';
import { setQueueState } from './queue.js';
import { scheduleUsageRefresh } from './drawers.js';
import { isSubagentThread, notifyTurnFinished, refreshAttention } from './notify.js';
import { endRunning, fetchThreadDetail, handleStreamEvent, isThreadRunning, loadThreadDetail, markThreadRunning, renderChildBanner } from './main.js';
import { api } from './api.js';
import { normalizeUsage, mergeUsage } from './normalize.js';
import { newLiveTurn, liveTurnFor, applyLiveEvent, alignTextDelta, liveTurnFromSnapshot, mergeLiveTurn, isStaleTurnEvent } from './live.js';

/* One EventSource per streaming thread. Background streams keep the sidebar
   status (and the persisted transcript) honest while you look elsewhere. */
export function closeThreadStream(threadId) {
  const rec = state.streams.get(threadId);
  state.subagentStreams.delete(threadId);
  if (!rec) return;
  state.streams.delete(threadId);
  rec.closed = true;
  clearTimeout(rec.retry);
  rec.retry = 0;
  if (rec.watchdog) {
    clearInterval(rec.watchdog);
    rec.watchdog = 0;
  }
  const es = rec.es;
  rec.es = null;
  if (es) {
    es.onmessage = null;
    es.onopen = null;
    es.onerror = null;
    try { es.close(); } catch { /* ignore */ }
  }
  if (state.activeStreamId === threadId) {
    state.activeStreamId = null;
    state.esOpen = false;
  }
}

export function closeEvents() {
  if (state.activeStreamId) closeThreadStream(state.activeStreamId);
}

export function closeAllStreams() {
  for (const id of [...state.streams.keys()]) closeThreadStream(id);
}

/* Resume cursor: the server replays events after `after`, so a reconnect or a
   thread switch never loses a delta (and never re-applies one either). */
export function threadStreamUrl(threadId) {
  const params = new URLSearchParams();
  if (state.token) params.set('token', state.token);
  const last = state.lastSeq.get(threadId) || 0;
  if (last > 0) params.set('after', String(last));
  const query = params.toString();
  return `/api/threads/${encodeURIComponent(threadId)}/events${query ? `?${query}` : ''}`;
}

export function openThreadStream(threadId) {
  const existing = state.streams.get(threadId);
  if (existing) return existing;
  if (!('EventSource' in window)) {
    setConn('offline', 'no SSE');
    return null;
  }

  const rec = {
    id: threadId,
    es: null,
    open: false,
    reconnected: false,
    synced: false,
    pendingSnapshot: null,
    closed: false,
    dropped: 0,
    retry: 0,
    attempt: 0,
    lastActivity: Date.now(),
    watchdog: 0,
  };
  state.streams.set(threadId, rec);
  attachThreadStream(rec);
  return rec;
}

/* Reconnect by hand instead of letting EventSource retry its original URL, so
   every attempt carries a fresh ?after=<lastSeq> cursor. */
export function attachThreadStream(rec) {
  if (!rec || rec.closed || !state.streams.has(rec.id)) return;
  const threadId = rec.id;

  let source;
  try {
    source = new EventSource(threadStreamUrl(threadId));
  } catch {
    rec.open = false;
    scheduleThreadReconnect(rec);
    return;
  }
  rec.es = source;

  const stopWatchdog = () => {
    if (rec.watchdog) {
      clearInterval(rec.watchdog);
      rec.watchdog = 0;
    }
  };

  const onEvent = (message) => {
    rec.lastActivity = Date.now();
    if (!message || !message.data) return;
    let parsed;
    try { parsed = JSON.parse(message.data); } catch { return; }
    if (!parsed || typeof parsed !== 'object') return;
    if (!parsed.type && message.type) parsed.type = message.type;
    routeStreamEvent(threadId, parsed);
  };

  /* SSE comment heartbeats (`: ping`) may surface as a ping event in some
     browsers/test doubles; either way they refresh the watchdog. */
  if (typeof source.addEventListener === 'function') {
    source.addEventListener('ping', () => { rec.lastActivity = Date.now(); });
  }

  source.onopen = () => {
    rec.open = true;
    rec.lastActivity = Date.now();
    rec.attempt = 0;
    rec.dropped = 0;
    const reconnected = rec.reconnected;
    rec.reconnected = false;
    if (threadId !== state.currentThreadId) {
      /* Replay already refilled the gap; a snapshot is cheap insurance. */
      if (reconnected && isThreadRunning(threadId)) refreshLiveFromDetail(threadId);
      return;
    }
    state.esOpen = true;
    setConn('live', 'stream live');
    if (reconnected) {
      if (isThreadRunning(threadId)) reconcileLiveTurn(threadId);
      else loadThreadDetail(threadId).catch(() => { /* non-fatal */ });
    } else if (!rec.synced && isThreadRunning(threadId)) {
      /* First subscription to a running thread: close the snapshot/GET gap. */
      rec.synced = true;
      reconcileLiveTurn(threadId);
    } else {
      rec.synced = true;
    }
  };

  if (typeof setInterval === 'function') {
    stopWatchdog();
    rec.watchdog = setInterval(() => {
      if (!rec.open || rec.closed) return;
      if (Date.now() - rec.lastActivity <= STREAM_STALE_MS) return;
      /* Half-open connection with no heartbeat: cut it and resume by hand so
         the fresh request carries ?after=<lastSeq>. */
      stopWatchdog();
      rec.open = false;
      if (rec.es === source) rec.es = null;
      source.onmessage = null;
      source.onopen = null;
      source.onerror = null;
      try { source.close(); } catch { /* ignore */ }
      if (threadId === state.currentThreadId) {
        state.esOpen = false;
        setConn('reconnecting', 'reconnecting');
      }
      scheduleThreadReconnect(rec);
    }, 15000);
  }

  source.onerror = () => {
    rec.open = false;
    stopWatchdog();
    if (threadId === state.currentThreadId) {
      state.esOpen = false;
      setConn('reconnecting', 'reconnecting');
    }
    if (rec.es === source) rec.es = null;
    source.onmessage = null;
    source.onopen = null;
    source.onerror = null;
    try { source.close(); } catch { /* ignore */ }
    scheduleThreadReconnect(rec);
  };

  source.onmessage = onEvent;
}

export function scheduleThreadReconnect(rec) {
  if (!rec || rec.closed || rec.retry || !state.streams.has(rec.id)) return;
  rec.reconnected = true;
  const delay = Math.min(STREAM_RETRY_MS * Math.max(1, rec.attempt), STREAM_RETRY_MAX_MS);
  rec.attempt = Math.min(rec.attempt + 1, 10);
  rec.retry = setTimeout(() => {
    rec.retry = 0;
    attachThreadStream(rec);
  }, delay);
}

/* Mobile browsers can suspend EventSource while asleep without firing a normal
   error/retry cycle. Close the stale connection and immediately reattach so the
   new request carries ?after=<lastSeq> and replays anything missed. */
export function reconnectActiveStreams(force = false) {
  for (const rec of state.streams.values()) {
    if (!rec || rec.closed) continue;
    const healthy = !force
      && rec.open
      && (!rec.es || rec.es.readyState === undefined || rec.es.readyState === 1)
      && Date.now() - (rec.lastActivity || 0) < STREAM_RESUME_STALE_MS;
    if (healthy) continue;
    clearTimeout(rec.retry);
    rec.retry = 0;
    if (rec.watchdog) {
      clearInterval(rec.watchdog);
      rec.watchdog = 0;
    }
    const es = rec.es;
    rec.es = null;
    rec.open = false;
    if (es) {
      es.onmessage = null;
      es.onopen = null;
      es.onerror = null;
      try { es.close(); } catch { /* ignore */ }
    }
    rec.reconnected = true;
    attachThreadStream(rec);
  }
}

export function connectEvents(threadId) {
  state.activeStreamId = threadId;
  const rec = openThreadStream(threadId);
  if (!rec) return;
  state.esOpen = rec.open;
  if (rec.open) setConn('live', 'stream live');
}

/* Snapshot resync: the authoritative fix for gaps, stale seqs, and
   snapshot_required. Throttled so a bad cursor can never loop; an edited
   transcript forces a fresh reload so truncated history is reflected. */
export function resyncThread(threadId, force = false) {
  if (!threadId) return;
  const now = Date.now();
  if (!force && now - (state.resyncAt.get(threadId) || 0) < RESYNC_MIN_MS) return;
  state.resyncAt.set(threadId, now);
  if (threadId === state.currentThreadId) {
    if (force) loadThreadDetail(threadId).catch(() => { /* keep streamed view */ });
    else reconcileLiveTurn(threadId);
  } else refreshLiveFromDetail(threadId);
}

export function routeStreamEvent(streamId, event) {
  const type = String(event.type || '');
  if (!STREAM_TYPES.includes(type)) return;
  const threadId = String(event.threadId || streamId || '');
  if (!threadId) return;

  const seq = Number(event.seq) || 0;
  /* A snapshot_required frame means the server evicted our cursor or restarted
     (its seq may be 0 or lower than our pre-restart cursor). Always accept it
     and reset lastSeq to the server's current seq so subsequent live events
     are not silently dropped as stale. */
  if (type === 'snapshot_required') {
    if (seq > 0) state.lastSeq.set(threadId, seq);
    else state.lastSeq.delete(threadId);
    const rec = state.streams.get(streamId);
    if (rec) rec.dropped = 0;
    resyncThread(threadId, event.summary === 'edit');
    return;
  }

  /* Idempotent resume: a replayed event must never be applied twice. */
  if (seq > 0) {
    const known = state.lastSeq.get(threadId) || 0;
    if (seq <= known) {
      const rec = state.streams.get(streamId);
      if (rec) {
        rec.dropped = (rec.dropped || 0) + 1;
        /* A long run of stale seqs usually means the daemon restarted and its
           counter reset; drop the cursor and resync instead of stalling. */
        if (rec.dropped > 8) {
          rec.dropped = 0;
          state.lastSeq.delete(threadId);
          resyncThread(threadId);
        }
      }
      return;
    }
    state.lastSeq.set(threadId, seq);
    const rec = state.streams.get(streamId);
    if (rec) rec.dropped = 0;
  }

  /* Queue state is thread metadata: update the bar and never seed a turn. */
  if (type === 'queue_updated') {
    setQueueState(threadId, event.queue);
    return;
  }

  /* Usage is thread telemetry, not turn content: merge it (providers emit
     partial readings) and never let it seed a fake live turn. */
  if (type === 'usage_update') {
    const raw = event.usage && typeof event.usage === 'object' ? event.usage : event;
    const usage = normalizeUsage(raw);
    if (usage) {
      state.threadUsage.set(threadId, mergeUsage(state.threadUsage.get(threadId), usage));
      if (threadId === state.currentThreadId) renderContextMeter();
      if (raw.final) scheduleUsageRefresh();
    }
    return;
  }

  // A child may outlive the parent turn. A late update must never seed
  // an empty parent snapshot or become the start time of the next prompt.
  if (type === 'subagent_update' && !event.turnId && !isThreadRunning(threadId)
      && threadId === state.currentThreadId) {
    handleStreamEvent(event);
    return;
  }

  let subagentRunningChanged = false;
  /* Keep the per-thread cache hot for every event, including threads that are
     not on screen. Terminal events clear it (the transcript is persisted). */
  if (type !== 'thread_updated' && type !== 'done' && type !== 'error'
    && type !== 'question' && type !== 'question_resolved'
    && type !== 'queue_updated' && (type !== 'user_message' || event.turnId)) {
    let live = liveTurnFor(threadId);
    const eventTurn = String(event.turnId || '');
    if (eventTurn && live.turnId && live.turnId !== eventTurn) {
      /* A new turn began while this stream was away: cached text, tools and
         subagent cards belong to the previous turn and must not bleed in. */
      live = newLiveTurn(threadId, live.provider, live.model);
      state.liveTurns.set(threadId, live);
      if (threadId === state.currentThreadId && state.turn && !state.turn.finished) {
        finishTurn(state.turn);
        state.turn = null;
      }
    }
    if (eventTurn) live.turnId = eventTurn;
    if (seq > 0) live.seq = seq;
    if (!live.provider || !live.model) {
      const listed = state.threads.find((thread) => thread.id === threadId);
      const source = listed || (state.currentThread?.id === threadId ? state.currentThread : null);
      if (source) {
        live.provider = live.provider || source.provider || '';
        live.model = live.model || source.model || '';
      }
    }

    let payload = event;
    /* Offsets make text assembly exact: overlaps are trimmed, gaps resync. */
    if (type === 'text_delta' && typeof event.offset === 'number') {
      const tail = alignTextDelta(live, event.text, event.offset);
      if (tail === null) {
        const failures = (state.offsetGaps.get(threadId) || 0) + 1;
        state.offsetGaps.set(threadId, failures);
        if (failures <= OFFSET_GAP_RESYNCS) {
          resyncThread(threadId);
          return;
        }
        /* Snapshot and stream disagree about the cursor: trust the stream text
           rather than dropping deltas forever. */
        state.offsetGaps.delete(threadId);
      } else {
        state.offsetGaps.delete(threadId);
        if (!tail) return; // already applied
        payload = { ...event, text: tail };
      }
    }

    const hadRunningSub = type === 'subagent_update' && runningSubagentsFor(threadId).length > 0;
    applyLiveEvent(live, payload);
    if (type === 'subagent_update') {
      subagentRunningChanged = (runningSubagentsFor(threadId).length > 0) !== hadRunningSub;
    }
    refreshOpenSubagentLive(threadId);
    event = payload;
  }

  if (state.currentThreadId === threadId) {
    const wasRunning = isThreadRunning(threadId);
    handleStreamEvent(event);
    if (type === 'subagent_update' && subagentRunningChanged && wasRunning) renderThreads();
    return;
  }
  handleBackgroundStreamEvent(threadId, event, subagentRunningChanged);
}

/* Only the latest request on this subscription can restore a live turn.
   endRunning invalidates it even if a queued turn starts immediately. */
function fetchLiveSnapshot(threadId, apply) {
  const stream = state.streams.get(threadId);
  const request = fetchThreadDetail(threadId);
  if (stream) stream.pendingSnapshot = request;
  return request.then((detail) => {
    if (state.streams.get(threadId) !== stream) return;
    if (stream && stream.pendingSnapshot !== request) return;
    apply(detail);
  }).finally(() => {
    if (stream?.pendingSnapshot === request) stream.pendingSnapshot = null;
  });
}

/* Rebuild the on-screen streaming turn from the authoritative REST snapshot.
   Called after an EventSource reconnect, where deltas may have been lost. */
export function reconcileLiveTurn(threadId) {
  /* Thread hydration already fetches the authoritative snapshot and merges it;
     don't duplicate that request while the initial GET is in flight. */
  if (state.loadingId === threadId) return;
  return fetchLiveSnapshot(threadId, ({ thread, activeTurn, pendingQuestion }) => {
    if (state.currentThreadId !== threadId) return;
    if (state.loadingId === threadId) return; // hydration merges the snapshot itself
    if (pendingQuestion) {
      state.pendingQuestions.set(threadId, pendingQuestion);
      refreshAttention();
      renderQuestionModal();
      renderThreads();
    } else if (!activeTurn && state.pendingQuestions.delete(threadId)) {
      refreshAttention();
      renderQuestionModal();
      renderThreads();
    }
    if (!activeTurn) {
      state.liveTurns.delete(threadId);
      if (!thread || thread.status !== 'running') {
        endRunning(threadId, thread?.status === 'error' ? 'error' : 'idle');
      }
      return;
    }
    const live = mergeLiveTurn(
      liveTurnFromSnapshot(activeTurn, thread, threadId),
      state.liveTurns.get(threadId),
    );
    state.liveTurns.set(threadId, live);
    if (live.seq > (state.lastSeq.get(threadId) || 0)) state.lastSeq.set(threadId, live.seq);
    if (!isThreadRunning(threadId)) markThreadRunning(threadId);

    const stick = isNearBottom();
    const existing = state.turn && !state.turn.finished ? state.turn : null;
    if (existing && (!live.turnId || !existing.turnId || existing.turnId === live.turnId)) {
      patchLiveTurn(existing, live, stick);
    } else {
      if (existing) {
        disposeTurn(existing);
        existing.root.remove();
        state.turn = null;
      }
      seedLiveTurn(live, stick);
    }
  }).catch(() => { /* keep whatever already streamed */ });
}

/* Refill a background thread's cache after its stream reconnects. */
export function refreshLiveFromDetail(threadId) {
  return fetchLiveSnapshot(threadId, ({ thread, activeTurn, pendingQuestion }) => {
    if (state.currentThreadId === threadId) return;
    if (pendingQuestion) {
      state.pendingQuestions.set(threadId, pendingQuestion);
      refreshAttention();
      renderThreads();
    } else if (!activeTurn && state.pendingQuestions.delete(threadId)) {
      refreshAttention();
      renderThreads();
    }
    if (activeTurn) {
      const remote = liveTurnFromSnapshot(activeTurn, thread, threadId);
      state.liveTurns.set(threadId, mergeLiveTurn(remote, state.liveTurns.get(threadId)));
      markThreadRunning(threadId);
      refreshOpenSubagentLive(threadId);
      return;
    }
    state.liveTurns.delete(threadId);
    if (isThreadRunning(threadId)) endRunning(threadId, thread?.status === 'error' ? 'error' : 'idle');
    finishAgentPane(threadId, thread?.status === 'error' ? 'error' : 'done');
  }).catch(() => { /* non-fatal */ });
}

const lastSubagentRunning = new Map(); // threadId -> sidebar running boolean

export function handleBackgroundStreamEvent(threadId, event, subagentRunningChanged) {
  const type = String(event.type || '');

  if (type === 'question' || type === 'question_resolved') {
    handleQuestionEvent(threadId, type, event);
    return;
  }

  if (type === 'thread_updated') {
    const title = String(event.summary || event.title || '').trim();
    if (!title) return;
    const listed = state.threads.find((thread) => thread.id === threadId);
    if (listed && listed.title !== title) {
      listed.title = title;
      renderThreads();
      if (state.currentThread?.parentId === threadId) renderChildBanner();
    }
    return;
  }

  if (type === 'done' || type === 'error') {
    if (isStaleTurnEvent(threadId, event)) return;
    /* Capture subagent and active status before endRunning clears them. */
    const isSubagent = state.subagentStreams.has(threadId) || isSubagentThread(threadId);
    const wasActive = isThreadRunning(threadId) || Boolean(state.liveTurns.get(threadId));
    lastSubagentRunning.delete(threadId);
    endRunning(threadId, type === 'error' ? 'error' : 'idle');
    finishAgentPane(threadId, type === 'error' ? 'error' : 'done');
    if (!isSubagent && wasActive) {
      if (type === 'error') notifyTurnFinished(threadId, 'error', friendlyError(event.error || event.text || ''));
      else notifyTurnFinished(threadId, event.status || 'done');
    }
    return;
  }

  if (type === 'user_message') {
    markThreadRunning(threadId);
    return;
  }

  if (type !== 'subagent_update') {
    markThreadRunning(threadId);
    return;
  }
  const hasRunningSub = runningSubagentsFor(threadId).length > 0;
  const previous = lastSubagentRunning.has(threadId)
    ? lastSubagentRunning.get(threadId)
    : !hasRunningSub;
  lastSubagentRunning.set(threadId, hasRunningSub);
  const changed = subagentRunningChanged === undefined
    ? previous !== hasRunningSub
    : Boolean(subagentRunningChanged);
  if (changed) renderThreads();
}
