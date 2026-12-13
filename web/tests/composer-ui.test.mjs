import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp } from './harness.mjs';

const app = loadApp();
const { document } = app;

/* The harness strips boot(), which is where main.js binds the prompt 'input'
   event to setRunningUI(). syncRunningFromList() is exposed by the harness
   and ends in the same setRunningUI() call, so wiring 'input' to it here
   exercises the real send-button disabled logic without a browser. */
function setupComposer() {
  for (const key of Object.keys(app.dom)) delete app.dom[key];
  const nodes = {
    app: 'div',
    prompt: 'textarea',
    sendBtn: 'button',
    cancelBtn: 'button',
    attachBtn: 'button',
  };
  for (const [key, tag] of Object.entries(nodes)) app.dom[key] = document.createElement(tag);
  app.dom.prompt.value = '';
  app.dom.prompt.addEventListener('input', () => app.syncRunningFromList());

  app.state.currentThreadId = 'composer-thread';
  app.state.currentThread = null;
  app.state.drafting = false;
  app.state.creating = false;
  app.state.threads = [];
  app.state.pendingAttachments = [];
  app.state.runningThreads.delete('composer-thread');
  app.state.cancelling.delete('composer-thread');
  app.syncRunningFromList();
  return app.dom;
}

test('send button is disabled with an empty prompt and enabled after typing', () => {
  const dom = setupComposer();

  assert.equal(dom.sendBtn.disabled, true);
  assert.equal(dom.prompt.disabled, false);

  dom.prompt.value = 'hello';
  dom.prompt.dispatch('input');
  assert.equal(dom.sendBtn.disabled, false);
  assert.equal(dom.sendBtn.getAttribute('aria-label'), 'Send message');

  dom.prompt.value = '   ';
  dom.prompt.dispatch('input');
  assert.equal(dom.sendBtn.disabled, true);

  dom.prompt.value = '';
  dom.prompt.dispatch('input');
  assert.equal(dom.sendBtn.disabled, true);
});

test('an attachment alone enables send, like typed text', () => {
  const dom = setupComposer();

  app.state.pendingAttachments.push({ id: 'att-1', name: 'shot.png' });
  dom.prompt.dispatch('input');
  assert.equal(dom.sendBtn.disabled, false);

  app.state.pendingAttachments = [];
  dom.prompt.dispatch('input');
  assert.equal(dom.sendBtn.disabled, true);
});

test('while a turn runs, Stop is shown and the send button becomes Queue', () => {
  const dom = setupComposer();

  app.state.threads = [{ id: 'composer-thread', title: 'Running', status: 'running' }];
  app.syncRunningFromList();
  assert.equal(dom.cancelBtn.hidden, false);

  dom.prompt.value = 'follow up later';
  dom.prompt.dispatch('input');
  assert.equal(dom.sendBtn.disabled, false);
  assert.equal(dom.sendBtn.title, 'Queue follow-up');
  assert.equal(dom.sendBtn.getAttribute('aria-label'), 'Queue follow-up');
});
