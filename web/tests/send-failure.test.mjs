import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp } from './harness.mjs';

function setupSendThread() {
  const app = loadApp();
  const { dom, state, document } = app;
  for (const key of Object.keys(dom)) delete dom[key];
  const tags = {
    app: 'div',
    messages: 'div',
    messagesInner: 'div',
    attachmentTray: 'div',
    prompt: 'textarea',
    sendBtn: 'button',
    cancelBtn: 'button',
    attachBtn: 'button',
    threadList: 'div',
    threadEmpty: 'div',
    threadTitle: 'div',
    subagentBar: 'div',
    toasts: 'div',
  };
  for (const [key, tag] of Object.entries(tags)) dom[key] = document.createElement(tag);
  dom.prompt.value = '';
  state.currentThreadId = 'thr_send';
  state.currentThread = {
    id: 'thr_send',
    title: 'Send thread',
    cwd: '',
    provider: 'opencode',
    model: 'm',
    status: 'idle',
    resolved: false,
  };
  state.threads = [{ id: 'thr_send', title: 'Send thread', status: 'idle' }];
  state.selection = { provider: 'opencode', model: 'm' };
  state.runningThreads.clear();
  state.cancelling.clear();
  state.liveTurns.clear();
  state.lastSeq.clear();
  state.offsetGaps.clear();
  state.pendingAttachments = [];
  state.pendingUserEchoes = [];
  state.drafting = false;
  state.creating = false;
  state.loadingId = null;
  state.detailLoaded = true;
  state.turn = null;
  state.messages = [];
  app.setFetch(async () => ({
    ok: false,
    status: 500,
    statusText: 'Error',
    headers: { get: () => '' },
    text: async () => 'boom',
  }));
  return app;
}

test('failed send removes the optimistic user bubble and pending echo, keeping restored attachments', async () => {
  const app = setupSendThread();
  const { dom, state } = app;
  state.pendingAttachments = [{
    id: 'att-local-1',
    name: 'shot.png',
    mimeType: 'image/png',
    file: null,
    url: 'blob:keep-me',
  }];
  dom.prompt.value = 'will fail';

  await app.sendMessage();

  assert.equal(dom.messagesInner.querySelectorAll('.msg-user').length, 0);
  assert.equal(dom.messagesInner.querySelectorAll('.msg-assistant').length, 1);
  assert.match(dom.messagesInner.textContent, /boom/);
  assert.equal(state.pendingUserEchoes.length, 0);
  assert.equal(dom.prompt.value, 'will fail');
  assert.equal(state.pendingAttachments.length, 1);
  assert.equal(state.pendingAttachments[0].url, 'blob:keep-me');
});
