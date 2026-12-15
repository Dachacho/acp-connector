import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp } from './harness.mjs';

test('live assistant turn shows a run-duration from its start and freezes on finish', () => {
  const app = loadApp();
  const start = Date.now() - 65_000;
  const turn = app.createAssistantTurn({ provider: 'opencode', model: 'm', startedAt: start });

  const duration = turn.meta.querySelector('.run-duration');
  assert.ok(duration, 'assistant meta should carry .run-duration');
  assert.match(duration.textContent, /^\d+m \d{2}s$|^\d+s$/);

  app.finishTurn(turn, start + 125_000);
  assert.equal(duration.textContent, '2m 05s');
  assert.equal(turn.durationTimer, 0);
});

test('run-duration formats sub-hour, minute and hour spans compactly', () => {
  const app = loadApp();
  const start = 1_700_000_000_000;
  const cases = [[9_000, '9s'], [65_000, '1m 05s'], [3_661_000, '1h 01m']];
  for (const [elapsed, label] of cases) {
    const turn = app.createAssistantTurn({ provider: 'acp', model: 'm', startedAt: start });
    app.finishTurn(turn, start + elapsed);
    assert.equal(turn.meta.querySelector('.run-duration').textContent, label);
  }
});

test('hydrated live turns recover the start timestamp for the elapsed clock', () => {
  const app = loadApp();
  app.state.currentThread = { provider: 'acp', model: 'm' };
  app.dom.messagesInner = app.document.createElement('div');

  const live = app.newLiveTurn('t1', 'acp', 'm');
  live.startedAt = Date.now() - 65_000;
  const turn = app.seedLiveTurn(live, false);

  assert.match(turn.meta.querySelector('.run-duration').textContent, /^1m 0[45]s$/);
});

test('persisted main assistant messages recover elapsed time from user/assistant timestamps', () => {
  const app = loadApp();
  const message = {
    role: 'assistant',
    provider: 'acp',
    content: 'done',
    createdAt: 1_700_000_205_000,
  };

  const withStart = app.renderMessage(message, '', true, 1_700_000_200_000);
  assert.equal(withStart.querySelector('.run-duration').textContent, '5s');

  /* Child/subagent transcripts render without a turn start and stay unchanged. */
  const withoutStart = app.renderMessage(message, '', false);
  assert.equal(withoutStart.querySelector('.run-duration'), null);
});

test('mergeLiveTurn keeps the earliest known turn start', () => {
  const app = loadApp();
  const remote = app.newLiveTurn('t1');
  const local = app.newLiveTurn('t1');
  remote.startedAt = 2_000;
  local.startedAt = 1_000;

  assert.equal(app.mergeLiveTurn(remote, local).startedAt, 1_000);

  remote.startedAt = 0;
  assert.equal(app.mergeLiveTurn(remote, local).startedAt, 1_000);
});
