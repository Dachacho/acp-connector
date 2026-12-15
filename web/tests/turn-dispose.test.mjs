import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp } from './harness.mjs';

test('disposeTurn clears render and thought timers, is null-safe and idempotent', () => {
  const app = loadApp();
  app.disposeTurn(null);
  app.disposeTurn(undefined);

  const turn = { renderTimer: 12, thoughtFrame: 34 };
  app.disposeTurn(turn);
  assert.equal(turn.renderTimer, 0);
  assert.equal(turn.thoughtFrame, 0);

  app.disposeTurn(turn);
  assert.equal(turn.renderTimer, 0);
  assert.equal(turn.thoughtFrame, 0);
});

test('finishTurn and renderMessages dispose pending timers before dropping the turn', () => {
  const app = loadApp();
  const { dom, state, document } = app;
  state.currentThreadId = 't1';
  dom.messages = document.createElement('div');
  dom.messagesInner = document.createElement('div');
  state.turn = null;

  const finished = app.beginTurn({ provider: 'opencode', model: 'm' });
  finished.renderTimer = 101;
  finished.thoughtFrame = 202;
  app.finishTurn(finished);
  assert.equal(finished.renderTimer, 0);
  assert.equal(finished.thoughtFrame, 0);
  assert.equal(state.turn, null);

  const replaced = app.beginTurn({ provider: 'opencode', model: 'm' });
  replaced.renderTimer = 303;
  replaced.thoughtFrame = 404;
  app.renderMessages([], false);
  assert.equal(replaced.renderTimer, 0);
  assert.equal(replaced.thoughtFrame, 0);
  assert.equal(state.turn, null);
});
