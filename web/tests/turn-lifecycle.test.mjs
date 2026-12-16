import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp } from './harness.mjs';

/* Safari <= 18.3 lacks Iterator.prototype.flatMap, so modelGroups() must not
   call .flatMap() directly on a MapIterator. Simulate that environment by
   deleting the (configurable) helper for the duration of the test. */
test('modelGroups groups effort variants without Iterator.prototype.flatMap', () => {
  const app = loadApp();
  const hadFlatMap = Object.prototype.hasOwnProperty.call(Iterator.prototype, 'flatMap');
  const original = Iterator.prototype.flatMap;

  delete Iterator.prototype.flatMap;
  try {
    app.state.models = [
      { provider: 'acp', id: 'gemini-4-neon-high', label: 'Gemini 4 Neon (High)' },
      { provider: 'acp', id: 'gemini-4-neon-low', label: 'Gemini 4 Neon (Low)' },
      { provider: 'acp', id: 'gemini-4-neon', label: 'Gemini 4 Neon' },
    ];

    const groups = app.modelGroups();

    assert.equal(groups.length, 1);
    assert.equal(groups[0].baseId, 'gemini-4-neon');
    assert.equal([...groups[0].efforts].join(','), 'default,low,high');
    /* The haystack must still carry every variant id/label for search. */
    assert.ok(groups[0].haystack.includes('gemini-4-neon-high'));
    assert.ok(groups[0].haystack.includes('gemini-4-neon-low'));
  } finally {
    if (hadFlatMap) Iterator.prototype.flatMap = original;
    else delete Iterator.prototype.flatMap;
  }
});

test('stale done/error events are ignored only when both turn ids are known', () => {
  const app = loadApp();
  app.state.liveTurns.set('t1', { turnId: 'turn-b' });

  assert.equal(app.isStaleTurnEvent('t1', { turnId: 'turn-a' }), true);
  assert.equal(app.isStaleTurnEvent('t1', { turnId: 'turn-b' }), false);
  assert.equal(app.isStaleTurnEvent('t1', {}), false);

  app.state.liveTurns.delete('t1');
  assert.equal(app.isStaleTurnEvent('t1', { turnId: 'turn-a' }), false);
});

test('pruneThreadState drops every per-thread map and child link', () => {
  const app = loadApp();
  const state = app.state;
  const id = 'del-me';
  state.runningThreads.add(id);
  state.cancelling.add(id);
  state.liveTurns.set(id, {});
  state.lastSeq.set(id, 9);
  state.drafts.set(id, 'draft');
  state.pendingQuestions.set(id, {});
  state.resyncAt.set(id, 1);
  state.offsetGaps.set(id, 1);
  state.threadUsage.set(id, {});
  state.subagentStreams.add(id);
  state.subagentChildren.set(id, new Map([['child', 'c1']]));
  state.subagentChildren.set('parent', new Map([['child-id', id], ['keep', 'c2']]));

  app.pruneThreadState(id);

  for (const map of ['liveTurns', 'lastSeq', 'drafts', 'pendingQuestions', 'resyncAt', 'offsetGaps', 'threadUsage', 'subagentChildren']) {
    assert.equal(state[map].has(id), false, `${map} still has the deleted id`);
  }
  for (const set of ['runningThreads', 'cancelling', 'subagentStreams']) {
    assert.equal(state[set].has(id), false, `${set} still has the deleted id`);
  }
  assert.deepEqual([...state.subagentChildren.get('parent').values()], ['c2']);
});

test('isFinalToolStatus treats terminal states as final and running as in-flight', () => {
  const app = loadApp();
  assert.equal(app.isFinalToolStatus('done'), true);
  assert.equal(app.isFinalToolStatus('completed'), true);
  assert.equal(app.isFinalToolStatus('failed'), true);
  assert.equal(app.isFinalToolStatus('running'), false);
  assert.equal(app.isFinalToolStatus('pending'), false);
});

test('mergeLiveTurn: local terminal tool status wins over remote running', () => {
  const app = loadApp();
  const remote = app.newLiveTurn('t1');
  const local = app.newLiveTurn('t1');
  app.upsertLiveTool(remote, { id: 'x', name: 'read', status: 'running', summary: '' });
  app.upsertLiveTool(local, { id: 'x', name: 'read', status: 'done', summary: '42 lines' });

  const merged = app.mergeLiveTurn(remote, local);

  assert.equal(merged.tools.length, 1);
  assert.equal(merged.tools[0].status, 'done');
  assert.equal(merged.tools[0].summary, '42 lines');
});

test('mergeLiveTurn: remote terminal tool status is never regressed by local running', () => {
  const app = loadApp();
  const remote = app.newLiveTurn('t1');
  const local = app.newLiveTurn('t1');
  app.upsertLiveTool(remote, { id: 'x', name: 'read', status: 'done', summary: '42 lines' });
  app.upsertLiveTool(local, { id: 'x', name: 'read', status: 'running', summary: '' });

  const merged = app.mergeLiveTurn(remote, local);

  assert.equal(merged.tools[0].status, 'done');
  assert.equal(merged.tools[0].summary, '42 lines');
});

test('mergeLiveTurn: non-empty local summary fills an empty remote summary', () => {
  const app = loadApp();
  const remote = app.newLiveTurn('t1');
  const local = app.newLiveTurn('t1');
  app.upsertLiveTool(remote, { id: 'x', name: 'read', status: 'running', summary: '' });
  app.upsertLiveTool(local, { id: 'x', name: 'read', status: 'running', summary: 'partial output' });

  const merged = app.mergeLiveTurn(remote, local);

  assert.equal(merged.tools[0].status, 'running');
  assert.equal(merged.tools[0].summary, 'partial output');
});

test('mergeLiveTurn: tools missing from the remote snapshot are still added', () => {
  const app = loadApp();
  const remote = app.newLiveTurn('t1');
  const local = app.newLiveTurn('t1');
  app.upsertLiveTool(remote, { id: 'x', name: 'read', status: 'done' });
  app.upsertLiveTool(local, { id: 'x', name: 'read', status: 'done' });
  app.upsertLiveTool(local, { id: 'y', name: 'write', status: 'done' });

  const merged = app.mergeLiveTurn(remote, local);

  assert.equal(merged.tools.length, 2);
  assert.ok(merged.toolIndex.has('y'));
});

test('mergeLiveTurn: local terminal subagent status wins over remote running', () => {
  const app = loadApp();
  const remote = app.newLiveTurn('t1');
  const local = app.newLiveTurn('t1');
  app.upsertLiveSub(remote, { taskId: 'task-1', childThreadId: 'c1', title: 'sub', status: 'running' });
  app.upsertLiveSub(local, { taskId: 'task-1', childThreadId: 'c1', title: 'sub', status: 'done', summary: 'all set' });

  const merged = app.mergeLiveTurn(remote, local);

  assert.equal(merged.subs.length, 1);
  assert.equal(merged.subs[0].status, 'done');
  assert.equal(merged.subs[0].summary, 'all set');
});

test('applyLiveEvent and snapshot hydration keep tool_start detail distinct from tool_end output', () => {
  const app = loadApp();
  app.dom.messagesInner = app.document.createElement('div');
  const live = app.newLiveTurn('t1');
  app.applyLiveEvent(live, {
    type: 'tool_start',
    toolId: 'call-fail',
    toolName: 'bash',
    summary: 'rg missing',
  });
  app.applyLiveEvent(live, {
    type: 'tool_end',
    toolId: 'call-fail',
    toolName: 'bash',
    status: 'failed',
    summary: 'exit status 1',
  });

  assert.equal(live.tools.length, 1);
  assert.equal(live.tools[0].summary, 'rg missing');
  assert.equal(live.tools[0].output, 'exit status 1');

  const turn = app.seedLiveTurn(live, false);
  assert.equal(turn.toolsWrap.label.textContent, 'Ran rg missing · 1 failed');
  assert.equal(turn.tools.get('call-fail').output.textContent, 'exit status 1');

  app.patchLiveTurn(turn, live, false);
  assert.equal(turn.toolsWrap.label.textContent, 'Ran rg missing · 1 failed');
  assert.equal(turn.tools.get('call-fail').output.textContent, 'exit status 1');
});
