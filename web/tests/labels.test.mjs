import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp } from './harness.mjs';

test('providerLabel names the backends, not model vendors', () => {
  const app = loadApp();

  assert.equal(app.providerLabel('acp'), 'Antigravity');
  assert.equal(app.providerLabel('opencode'), 'OpenCode');
  assert.equal(app.providerLabel('ACP'), 'Antigravity');
  assert.equal(app.providerLabel(''), 'unknown');
});

test('renderMessage heads an assistant message with its actual model, not a vendor', () => {
  const app = loadApp();
  app.state.models = [
    { provider: 'opencode', id: 'opencode/subq-savant-1.4-free', label: 'SubQ Savant 1.4 Free' },
    { provider: 'acp', id: 'claude-opus-4', label: 'Claude Opus' },
  ];

  const free = app.renderMessage({
    role: 'assistant',
    provider: 'opencode',
    model: 'opencode/subq-savant-1.4-free',
    content: 'hello',
  });
  assert.equal(free.querySelector('.who').textContent, 'SubQ Savant 1.4 Free');
  assert.equal(free.querySelector('.model'), null);

  const opus = app.renderMessage({
    role: 'assistant',
    provider: 'acp',
    model: 'claude-opus-4',
    content: 'hello',
  });
  assert.equal(opus.querySelector('.who').textContent, 'Claude Opus');
});

test('user messages are flush cards with no hidden speaker header', () => {
  const app = loadApp();
  const msg = app.renderMessage({
    role: 'user',
    content: 'ship it',
    createdAt: Date.UTC(2026, 0, 2, 15, 4),
  });
  assert.ok(msg.classList.contains('msg-user'));
  assert.equal(msg.querySelector('.msg-user-meta'), null);
  assert.match(msg.textContent, /ship it/);
});

test('renderMessage falls back to the backend label when no model is recorded', () => {
  const app = loadApp();
  app.state.models = [];
  app.state.currentThread = null;

  const msg = app.renderMessage({ role: 'assistant', provider: 'acp', content: 'hello' });
  assert.equal(msg.querySelector('.who').textContent, 'Antigravity');
});

test('streaming turn header uses the selected model name, falling back to provider', () => {
  const app = loadApp();
  app.state.models = [
    { provider: 'acp', id: 'claude-opus-4', label: 'Claude Opus' },
  ];

  const turn = app.createAssistantTurn({ provider: 'acp', model: 'claude-opus-4' });
  assert.equal(turn.root.querySelector('.who').textContent, 'Claude Opus');
  assert.equal(turn.root.querySelector('.model'), null);

  const bare = app.createAssistantTurn({ provider: 'opencode', model: '' });
  assert.equal(bare.root.querySelector('.who').textContent, 'OpenCode');
});
