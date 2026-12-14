import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp, textOf } from './harness.mjs';

test('latest checkpoint shows paths, undo and interrupted restore only in its own thread', () => {
  const { dom, document, state, renderCheckpoint, normalizeThreadDetail } = loadApp();
  dom.messagesInner = document.createElement('div');
  state.currentThreadId = 'a';
  const { checkpoint } = normalizeThreadDetail({
    thread: { id: 'a' }, checkpoint: { id: 'v1', count: 1, paths: ['file.go'] },
  });
  renderCheckpoint('b', checkpoint);
  assert.equal(textOf(dom.messagesInner), '');
  renderCheckpoint('a', checkpoint);
  assert.match(textOf(dom.messagesInner), /file.go.*Revert changes/);
  renderCheckpoint('a', { ...checkpoint, undo: true });
  assert.match(textOf(dom.messagesInner), /Undo revert/);
  renderCheckpoint('a', { ...checkpoint, pending: true });
  assert.match(textOf(dom.messagesInner), /Resume restore/);
});
