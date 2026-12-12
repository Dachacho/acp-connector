import test from 'node:test';
import assert from 'node:assert/strict';

import { loadApp } from './harness.mjs';

const app = loadApp();

test('normalizeAttachments keeps server metadata and URL', () => {
  const attachments = app.normalizeAttachments([{
    id: 'att_1',
    name: 'screenshot.png',
    mimeType: 'image/png',
    sizeBytes: 2048,
    url: '/api/threads/thr_1/attachments/att_1',
  }]);
  assert.equal(attachments.length, 1);
  const att = attachments[0];
  assert.equal(att.id, 'att_1');
  assert.equal(att.name, 'screenshot.png');
  assert.equal(att.mimeType, 'image/png');
  assert.equal(att.url, '/api/threads/thr_1/attachments/att_1');
  assert.equal(att.sizeBytes, 2048);
});

test('normalizeMessage hydrates attachment thumbnails', () => {
  const message = app.normalizeMessage({
    id: 'msg_1',
    role: 'user',
    content: '',
    attachments: [{ id: 'att_1', name: 'shot.png', mimeType: 'image/png', url: '/api/threads/t/attachments/att_1' }],
  });
  assert.equal(message.content, '');
  assert.equal(message.attachments.length, 1);
  assert.equal(message.attachments[0].url, '/api/threads/t/attachments/att_1');
});

test('normalizeQueuedItems keeps image-only prompts', () => {
  const state = app.normalizeQueueState({
    items: [{
      id: 'q_1',
      content: '',
      attachments: [{ id: 'att_1', name: 'shot.png', mimeType: 'image/png', url: '/api/threads/t/attachments/att_1' }],
    }],
    paused: false,
  });
  assert.equal(state.items.length, 1);
  assert.equal(state.items[0].content, '');
  assert.equal(state.items[0].attachments[0].id, 'att_1');
});

test('normalizeQueuedItems still drops empty text-only prompts', () => {
  const state = app.normalizeQueueState({ items: [{ id: 'q_1', content: '   ' }], paused: false });
  assert.equal(state.items.length, 0);
});
