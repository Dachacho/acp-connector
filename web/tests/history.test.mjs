import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp } from './harness.mjs';

test('earlier history uses the oldest cursor and preserves the live turn', async () => {
  const app = loadApp();
  const { dom, state, document } = app;
  state.currentThreadId = 'example';
  dom.messages = document.createElement('div');
  dom.messagesInner = document.createElement('div');
  dom.messages.scrollTop = 30;
  dom.messages.scrollHeight = 500;
  const page = app.normalizeThreadDetail({ hasMore: true, messages: [{ seq: 8, role: 'user', content: 'latest' }] });
  dom.messagesInner.appendChild(app.historyFragment(page.messages, page.hasMore));
  const live = document.createElement('article');
  dom.messagesInner.appendChild(live);
  let url;
  app.setFetch(async path => {
    url = path;
    return new Response(JSON.stringify({ messages: [{ seq: 7, role: 'user', content: 'earlier' }] }));
  });
  const button = dom.messagesInner.childNodes[0];
  await [...button._listeners.get('click')][0]();
  assert.equal(url, '/api/threads/example?before=8');
  assert.match(dom.messagesInner.childNodes[0].textContent, /earlier/);
  assert.equal(dom.messagesInner.childNodes[2], live);
});

test('jump to latest stays available after the agent finishes', () => {
  const { dom, state, updateJumpButton } = loadApp();
  state.currentThreadId = 'example';
  state.turn = { finished: true };
  dom.jumpBtn = { hidden: true };
  dom.messages = { scrollTop: 0, scrollHeight: 1600, clientHeight: 600 };
  updateJumpButton();
  assert.equal(dom.jumpBtn.hidden, false);
  dom.messages.scrollTop = 1000;
  updateJumpButton();
  assert.equal(dom.jumpBtn.hidden, true);
});
