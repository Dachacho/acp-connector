import test from 'node:test';
import assert from 'node:assert/strict';

import { loadApp } from './harness.mjs';

const app = loadApp();

test('friendlyError strips provider prefixes and JSON-RPC codes', () => {
  assert.equal(app.friendlyError('acp: Internal error (code -32603)'), 'Internal error');
  assert.equal(app.friendlyError('opencode: execution failed: model overloaded'), 'Execution failed: model overloaded');
});

test('friendlyError maps known low-level failures to sentences', () => {
  assert.equal(app.friendlyError('acp: process exited (code -32000)'), 'The agent stopped unexpectedly. Send your message again to restart it.');
  assert.equal(app.friendlyError('Post "http://127.0.0.1:4096/api/session": dial tcp: connection refused'), 'Could not connect to the agent. Check that it is running.');
  assert.equal(app.friendlyError('TypeError: Failed to fetch'), 'Could not reach ramen. Check that the daemon is running.');
  assert.equal(app.friendlyError('context deadline exceeded'), 'The request timed out.');
});

test('friendlyError collapses JSON bodies to their message', () => {
  assert.equal(app.friendlyError('opencode: event stream: 500 Internal Server Error: {"error":{"message":"bad auth"}}'),
    'Event stream: 500 Internal Server Error: bad auth');
  assert.equal(app.friendlyError('{"message":"quota exceeded"}'), 'Quota exceeded');
  assert.equal(app.friendlyError('broken {json}'), 'Broken {json}');
});

test('friendlyError keeps friendly text and bounds long text', () => {
  assert.equal(app.friendlyError('Select a thread first.'), 'Select a thread first.');
  assert.equal(app.friendlyError(''), 'Something went wrong.');
  assert.equal(app.friendlyError(undefined), 'Something went wrong.');
  const long = app.friendlyError('x'.repeat(1000));
  assert.equal(long.length, 300);
  assert.ok(long.endsWith('…'));
});

test('friendlyError explains an agent that is not installed', () => {
  assert.equal(
    app.friendlyError("acp: start process: gemini isn't installed here. install antigravity so `agy` is on your PATH, sign in once, then try again."),
    "Gemini isn't installed here. install antigravity so `agy` is on your PATH, sign in once, then try again.",
  );
  assert.match(
    app.friendlyError('Post "http://127.0.0.1:4096/api/session": dial tcp 127.0.0.1:4096: connect: connection refused'),
    /^opencode isn't running/,
  );
  assert.equal(app.friendlyError('dial tcp 10.0.0.2:9000: connect: connection refused'), 'Could not connect to the agent. Check that it is running.');
});
