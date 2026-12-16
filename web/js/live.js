/* acp-connector web UI — live module. Native ES module, zero build step. */
import { state } from './state.js';
import { mergeActiveTools } from './normalize.js';

export function newLiveTurn(threadId, provider = '', model = '') {
  return {
    threadId,
    turnId: '',
    seq: 0,
    provider,
    model,
    startedAt: Date.now(),
    text: '',
    thought: '',
    tools: [],
    subs: [],
    toolIndex: new Map(),
    subIndex: new Map(),
  };
}

export function liveTurnFor(threadId) {
  let live = state.liveTurns.get(threadId);
  if (!live) {
    live = newLiveTurn(threadId);
    state.liveTurns.set(threadId, live);
  }
  return live;
}

export function isFinalToolStatus(status) {
  return Boolean(status) && !/running|start|pending|queued/i.test(String(status));
}

export function upsertLiveTool(live, raw) {
  const id = String(raw.id || raw.toolId || raw.name || `tool-${live.tools.length + 1}`);
  const at = live.toolIndex.get(id);
  const previous = at === undefined ? null : live.tools[at];
  const next = {
    id,
    name: String(raw.name || raw.toolName || previous?.name || 'tool'),
    status: String(raw.status || previous?.status || 'running'),
    summary: raw.summary !== undefined && raw.summary !== null && raw.summary !== ''
      ? String(raw.summary)
      : (previous?.summary || ''),
    output: raw.output !== undefined && raw.output !== null && raw.output !== ''
      ? String(raw.output)
      : (previous?.output || ''),
  };
  if (at === undefined) {
    live.toolIndex.set(id, live.tools.length);
    live.tools.push(next);
  } else {
    live.tools[at] = next;
  }
  return id;
}

export function upsertLiveSub(live, raw) {
  const taskId = String(raw.taskId || raw.id || raw.toolId || raw.childThreadId || '');
  const childThreadId = String(raw.childThreadId || '');
  const key = taskId || childThreadId;
  if (!key) return '';
  const at = live.subIndex.get(key);
  const previous = at === undefined ? null : live.subs[at];
  const next = {
    taskId: taskId || previous?.taskId || key,
    startedAt: raw.startedAt || previous?.startedAt || (raw.status === 'running' ? Date.now() : 0),
    finishedAt: raw.finishedAt || previous?.finishedAt || 0,
    childThreadId: childThreadId || previous?.childThreadId || '',
    title: String(raw.title || raw.toolName || previous?.title || 'subagent'),
    status: String(raw.status || previous?.status || 'running'),
    summary: raw.summary !== undefined && raw.summary !== null && raw.summary !== ''
      ? String(raw.summary)
      : (previous?.summary || ''),
    native: Boolean(raw.native) || Boolean(previous?.native),
    tools: mergeActiveTools(previous?.tools, raw.tools, raw.subagentTool),
  };
  if (at === undefined) {
    live.subIndex.set(key, live.subs.length);
    live.subs.push(next);
  } else {
    live.subs[at] = next;
  }
  return key;
}

/* Fold one SSE event into the per-thread cache. This runs for background
   threads too, which is what makes switching back lossless. */
export function applyLiveEvent(live, event) {
  switch (String(event.type || '')) {
    case 'text_delta':
      live.text += String(event.text || '');
      break;
    case 'thought_delta':
      live.thought += String(event.text || '');
      break;
    case 'tool_start':
      upsertLiveTool(live, {
        id: event.toolId,
        name: event.toolName,
        status: 'running',
        summary: event.summary || '',
      });
      break;
    case 'tool_end':
      upsertLiveTool(live, {
        id: event.toolId,
        name: event.toolName,
        status: event.status || 'done',
        output: event.summary || event.error || event.text || '',
      });
      break;
    case 'subagent_update':
      upsertLiveSub(live, {
        taskId: event.toolId,
        startedAt: event.startedAt,
        finishedAt: event.finishedAt,
        childThreadId: event.childThreadId,
        title: event.toolName,
        status: event.status || 'running',
        summary: event.summary || event.text || '',
        native: event.native,
        subagentTool: event.subagentTool,
      });
      break;
    default:
      break;
  }
}

/* Offset-aware text append. Returns the part worth appending, '' when the
   delta is already applied, or null when the stream skipped ahead (gap). */
export function alignTextDelta(live, text, offset) {
  const chunk = String(text || '');
  if (!chunk) return '';
  if (typeof offset !== 'number' || !Number.isFinite(offset) || offset < 0) return chunk;
  const current = String(live?.text || '').length;
  if (offset === current) return chunk;
  if (offset > current) return null;
  /* Overlap: the tail may still be new even when the head was replayed. */
  return chunk.slice(current - offset);
}

export function liveHasContent(live) {
  return Boolean(live) && (Boolean(live.text) || Boolean(live.thought)
    || live.tools.length > 0 || live.subs.length > 0);
}

export function liveTurnFromSnapshot(snapshot, thread, threadId) {
  const live = newLiveTurn(threadId, snapshot?.provider || thread?.provider || '', snapshot?.model || thread?.model || '');
  if (snapshot?.startedAt) live.startedAt = snapshot.startedAt;
  live.turnId = snapshot?.turnId || '';
  live.mirrored = Boolean(snapshot?.mirrored);
  live.seq = Number(snapshot?.seq) || 0;
  live.text = snapshot?.text || '';
  live.thought = snapshot?.thought || '';
  for (const tool of snapshot?.tools || []) upsertLiveTool(live, tool);
  for (const sub of snapshot?.subs || []) upsertLiveSub(live, sub);
  return live;
}

/* Snapshot fetches and SSE deltas can race. turnId tells us whether both copies
   describe the same turn; inside one turn the higher seq (then the longer
   prefix) wins, so hydrating never truncates text that already streamed in. */
export function mergeLiveTurn(remote, local) {
  if (!local) return remote;
  const remoteTurn = String(remote.turnId || '');
  const localTurn = String(local.turnId || '');
  if (remoteTurn && localTurn && remoteTurn !== localTurn) return remote; // stale cache
  if (!remoteTurn && localTurn) remote.turnId = localTurn;

  const remoteSeq = Number(remote.seq) || 0;
  const localSeq = Number(local.seq) || 0;
  if (localSeq > remoteSeq) remote.seq = localSeq;

  /* Keep the earliest real start so a reload/reconnect snapshot and the local
     cache agree on the turn's elapsed clock. */
  const remoteStart = Number(remote.startedAt) || 0;
  const localStart = Number(local.startedAt) || 0;
  if (localStart && (!remoteStart || localStart < remoteStart)) remote.startedAt = localStart;

  /* Text only ever grows inside a turn, so the longer prefix is the newer one. */
  if (String(local.text || '').length >= String(remote.text || '').length) remote.text = local.text;
  if (String(local.thought || '').length > String(remote.thought || '').length) remote.thought = local.thought;
  /* Only add entries the snapshot lacks: the snapshot may already hold a newer
     terminal status than the cache, and statuses must never move backwards.
     When the snapshot *does* already know the tool/sub, a local terminal status
     or a non-empty local summary still wins over a remote running/empty one. */
  for (const tool of local.tools) {
    const at = remote.toolIndex.get(tool.id);
    if (at === undefined) {
      upsertLiveTool(remote, tool);
      continue;
    }
    const remoteTool = remote.tools[at];
    if (isFinalToolStatus(tool.status) && !isFinalToolStatus(remoteTool.status)) {
      remoteTool.status = tool.status;
    }
    if (!remoteTool.summary && tool.summary) remoteTool.summary = tool.summary;
    if (!remoteTool.output && tool.output) remoteTool.output = tool.output;
  }
  for (const sub of local.subs) {
    const key = sub.taskId || sub.childThreadId;
    if (!key) continue;
    const at = remote.subIndex.get(key);
    if (at === undefined) {
      upsertLiveSub(remote, sub);
      continue;
    }
    const remoteSub = remote.subs[at];
    if (isFinalToolStatus(sub.status) && !isFinalToolStatus(remoteSub.status)) {
      remoteSub.status = sub.status;
    }
    if (!remoteSub.summary && sub.summary) remoteSub.summary = sub.summary;
    if (sub.native) remoteSub.native = true;
    remoteSub.tools = mergeActiveTools(remoteSub.tools, sub.tools);
  }
  return remote;
}

/* A done/error for a *previous* turn (a late or replayed event that lands after
   a follow-up turn started) must not finish the active turn or stop the thread.
   Only ignore when both sides carry an id; a missing id on either side means we
   cannot disambiguate and must let the turn finish normally. */
export function isStaleTurnEvent(threadId, event) {
  const eventTurn = String(event?.turnId || '');
  if (!eventTurn) return false;
  const live = state.liveTurns.get(threadId);
  const current = live ? String(live.turnId || '') : '';
  if (!current) return false;
  return current !== eventTurn;
}
