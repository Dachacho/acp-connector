import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp } from './harness.mjs';

const rich = [
  { provider: 'acp', id: 'gemini-4-neon-high', label: 'Gemini 4 Neon (High)' },
  { provider: 'opencode', id: 'opencode-go/deepseek-v4.1-flash', label: 'DeepSeek V4.1 Flash' },
  { provider: 'opencode', id: 'opencode/flint-v1.1-free', label: 'Flint 1.1 Free' },
  { provider: 'opencode', id: 'opencode/big-pickle', label: 'Big Pickle' },
];

const fallback = [
  { provider: 'acp', id: 'gemini-4-neon-high', label: 'Gemini 4 Neon (High)' },
  { provider: 'opencode', id: 'opencode-go/deepseek-v4.1-flash', label: 'DeepSeek V4.1 Flash' },
  { provider: 'opencode', id: 'opencode-go/deepseek-v4-pro', label: 'DeepSeek V4 Pro' },
];

test('a fallback response never shrinks a populated catalog', () => {
  const app = loadApp();
  assert.deepEqual(app.resolveModels(rich, fallback, true), rich);
});

test('a real catalog replaces the previous list even when smaller', () => {
  const app = loadApp();
  assert.deepEqual(app.resolveModels(rich, fallback, false), fallback);
});

test('first paint keeps the fallback when there is nothing to preserve', () => {
  const app = loadApp();
  assert.deepEqual(app.resolveModels([], fallback, true), fallback);
});

test('loadModels records which provider served a fallback list', async () => {
  const app = loadApp();
  app.setFetch(async () => ({
    ok: true,
    status: 200,
    headers: { get: () => 'application/json' },
    text: async () => JSON.stringify({
      models: [{ provider: 'codex', id: 'default', label: 'Codex (default)' }],
      fallback: true,
      fallbackProviders: ['codex'],
    }),
  }));
  await app.loadModels();
  assert.deepEqual(Array.from(app.state.modelsFallbackProviders), ['codex']);
  assert.equal(app.modelsWantedByHealth({ providers: [{ name: 'opencode', ok: true }] }), false);
});

test('a signed-out Codex fallback does not retry models on every health poll', () => {
  const app = loadApp();
  const health = { providers: [{ name: 'opencode', ok: true }] };
  app.state.modelsFallback = true;
  app.state.modelsFallbackProviders = ['codex'];
  assert.equal(app.modelsWantedByHealth(health), false);
  app.state.modelsFallbackProviders = ['opencode'];
  assert.equal(app.modelsWantedByHealth(health), true);
  app.state.modelsFallback = false;
  assert.equal(app.modelsWantedByHealth(health), false);
});

test('Codex and OpenCode can offer the same model independently', () => {
  const app = loadApp();
  app.state.models = ['codex', 'opencode'].map(provider => ({ provider, id: 'gpt-test', label: 'GPT Test' }));
  const groups = app.modelGroups();
  assert.equal(groups.length, 2);
  assert.equal(app.providerLabel('codex'), 'Codex');
  assert.equal(groups.find(group => group.provider === 'codex').variants.get('default').id, 'gpt-test');
});

test('Codex exposes the advertised levels in one row and preserves the selected effort', () => {
  const app = loadApp();
  const id = 'gpt-6.3-astra';
  const reasoningEfforts = ['low', 'medium', 'high', 'xhigh', 'max', 'ultra', 'persistent'];
  app.state.models = app.normalizeModels({ models: [
    { provider: 'codex', id, label: 'GPT-6.3-Astra', reasoningEfforts, defaultEffort: 'low' },
  ] });
  const groups = app.modelGroups();
  assert.equal(groups.length, 1);
  const group = groups[0];
  assert.equal(app.groupDefaultModel(group).id, id + '#effort=low');
  app.state.selection = { provider: 'codex', model: id + '#effort=ultra' };
  const row = app.modelRow(group, 0);
  assert.deepEqual(Array.from(row.querySelectorAll('.effort-pill'), pill => pill.dataset.effort), reasoningEfforts);
  assert.equal(row.querySelector('.effort-pill.is-on').textContent, 'Ultra');
  assert.equal(app.modelEffortBadge('codex', id + '#effort=persistent'), 'Persistent');
  assert.equal(group.variants.get('default').id, id);
});

test('Codex base model selection highlights and badges its default effort', () => {
  const app = loadApp();
  const id = 'gpt-6.3-astra';
  const reasoningEfforts = ['low', 'medium', 'high', 'xhigh', 'max', 'ultra', 'persistent'];
  app.state.models = app.normalizeModels({ models: [
    { provider: 'codex', id, label: 'GPT-6.3-Astra', reasoningEfforts, defaultEffort: 'low' },
  ] });
  const group = app.modelGroups()[0];
  app.state.selection = { provider: 'codex', model: id };
  assert.equal(app.activeGroupEffort(group), 'low');
  assert.equal(app.modelEffortBadge('codex', id), 'Low');
  const row = app.modelRow(group, 0);
  assert.equal(row.querySelector('.effort-pill.is-on').textContent, 'Low');
});

test('modelLabel strips effort suffixes when the exact model or catalog is absent', () => {
  const app = loadApp();
  app.state.models = [];
  assert.equal(app.modelLabel('codex', 'gpt-6.3-astra#effort=high'), 'gpt-6.3-astra');

  app.state.models = [{ provider: 'codex', id: 'gpt-6.3-astra', label: 'GPT-6.3-Astra' }];
  assert.equal(app.modelLabel('codex', 'gpt-6.3-astra#effort=high'), 'GPT-6.3-Astra');
  assert.equal(app.modelLabel('opencode', 'gpt-6.3-astra#effort=high'), 'gpt-6.3-astra');
  assert.equal(app.modelLabel('codex', 'gpt-other#effort=high'), 'gpt-other');
});

test('Claude effort levels expand like Codex and keep the base model as default', () => {
  const app = loadApp();
  const reasoningEfforts = ['low', 'medium', 'high', 'xhigh', 'max'];
  app.state.models = app.normalizeModels({ models: [
    { provider: 'claude', id: 'default', label: 'Default (recommended)', reasoningEfforts },
    { provider: 'claude', id: 'haiku', label: 'Haiku 5.5', reasoningEfforts },
  ] });
  const groups = app.modelGroups();
  assert.equal(groups.length, 2);
  const haiku = groups.find(group => group.baseId === 'haiku');
  assert.equal(app.groupDefaultModel(haiku).id, 'haiku');
  app.state.selection = { provider: 'claude', model: 'haiku#effort=high' };
  const row = app.modelRow(haiku, 0);
  assert.deepEqual(Array.from(row.querySelectorAll('.effort-pill'), pill => pill.dataset.effort), reasoningEfforts);
  assert.equal(row.querySelector('.effort-pill.is-on').textContent, 'High');
  assert.equal(app.providerLabel('claude'), 'Claude');
});
