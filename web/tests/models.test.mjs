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
