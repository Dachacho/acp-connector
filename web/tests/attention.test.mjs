import test from 'node:test';
import assert from 'node:assert/strict';

import { loadApp } from './harness.mjs';

const app = loadApp();

function reset() {
  app.state.threads = [];
  app.state.pendingQuestions.clear();
  app.state.runningThreads.clear();
  app.state.currentThreadId = null;
  app.state.currentThread = null;
  app.dom.threadList = app.document.createElement('ul');
  app.dom.threadEmpty = app.document.createElement('p');
}

function thread(overrides = {}) {
  return {
    id: 't1',
    title: 'Thread',
    cwd: '/tmp',
    status: 'running',
    resolved: false,
    updatedAt: 1,
    ...overrides,
  };
}

test('a pending question turns the status dot amber', () => {
  reset();
  app.state.pendingQuestions.set('t1', { id: 'q1', questions: [{ question: 'Continue?' }] });

  const row = app.threadRow(thread());
  assert.ok(row.classList.contains('is-attention'));
  assert.ok(!row.classList.contains('is-running'));
  const dot = row.querySelector('.thread-state');
  assert.ok(dot.classList.contains('is-attention'));
  assert.equal(dot.textContent, '');
  assert.equal(dot.title, 'Waiting for your answer');
});

test('a thread without a pending question keeps the running dot', () => {
  reset();
  const row = app.threadRow(thread());
  assert.ok(row.classList.contains('is-running'));
  const dot = row.querySelector('.thread-state');
  assert.ok(dot.classList.contains('is-running'));
  assert.equal(dot.textContent, '');
  assert.equal(dot.title, 'Streaming');
});

test('normalizeThread carries the pending question from the list payload', () => {
  const parsed = app.normalizeThread({
    id: 't1',
    title: 'Blocked',
    status: 'running',
    pendingQuestion: {
      id: 'q1',
      threadId: 't1',
      questions: [{ question: 'Pick one', options: ['a', 'b'] }],
    },
  });
  assert.equal(parsed.pendingQuestion.id, 'q1');
  assert.deepEqual(parsed.pendingQuestion.questions[0].options, ['a', 'b']);
});

test('syncRunningFromList hydrates pending questions from the thread list', () => {
  reset();
  app.state.threads = [
    app.normalizeThread({
      id: 't1',
      title: 'Blocked',
      status: 'running',
      pendingQuestion: { id: 'q1', threadId: 't1', questions: [{ question: 'Continue?' }] },
    }),
    app.normalizeThread({ id: 't2', title: 'Idle', status: 'idle' }),
  ];
  app.state.pendingQuestions.set('t2', { id: 'stale', questions: [{ question: 'Old?' }] });

  app.syncRunningFromList();

  assert.equal(app.state.pendingQuestions.get('t1')?.id, 'q1');
  assert.equal(app.state.pendingQuestions.has('t2'), false);
  assert.ok(app.state.runningThreads.has('t1'));
});

test('attentionTitle counts every thread waiting on the user', () => {
  reset();
  app.state.pendingQuestions.set('t1', { id: 'q1', questions: [] });
  assert.equal(app.pendingAttentionCount(), 1);
  assert.equal(app.attentionTitle('acp-connector'), '(1) acp-connector');

  app.state.pendingQuestions.set('t2', { id: 'q2', questions: [] });
  assert.equal(app.attentionTitle('acp-connector'), '(2) acp-connector');

  app.state.pendingQuestions.clear();
  assert.equal(app.attentionTitle('acp-connector'), 'acp-connector');
});

test('notifications default on and the toggle persists the mute', () => {
  reset();
  assert.equal(app.notificationsEnabled(), true);
  app.toggleNotifications();
  assert.equal(app.notificationsEnabled(), false);
  app.toggleNotifications();
  assert.equal(app.notificationsEnabled(), true);
});

test('the settings switch mirrors the persisted notification mute', () => {
  reset();
  const sw = app.document.createElement('button');
  app.dom.notifySwitch = sw;
  app.renderNotifyButton();
  assert.equal(sw.getAttribute('aria-checked'), 'true');
  assert.ok(sw.classList.contains('is-on'));

  app.toggleNotifications();
  assert.equal(sw.getAttribute('aria-checked'), 'false');
  assert.ok(!sw.classList.contains('is-on'));
  app.toggleNotifications();
  delete app.dom.notifySwitch;
});

test('the settings popover toggles and reports expanded state', () => {
  reset();
  const pop = app.document.createElement('div');
  pop.hidden = true;
  const btn = app.document.createElement('button');
  app.dom.settingsPop = pop;
  app.dom.settingsBtn = btn;

  app.toggleSettingsPop();
  assert.equal(pop.hidden, false);
  assert.equal(btn.getAttribute('aria-expanded'), 'true');
  app.closeSettingsPop();
  assert.equal(pop.hidden, true);
  assert.equal(btn.getAttribute('aria-expanded'), 'false');
  delete app.dom.settingsPop;
  delete app.dom.settingsBtn;
});

test('setConn updates the status light, mirrors the label, and toasts on a dropped live stream', () => {
  reset();
  const text = app.document.createElement('span');
  const btn = app.document.createElement('button');
  app.dom.settingsConnText = text;
  app.dom.settingsBtn = btn;
  app.dom.toasts = app.document.createElement('div');

  app.setConn('live', 'stream live');
  assert.equal(text.textContent, 'Live');
  assert.ok(btn.classList.contains('is-live'));
  app.toggleNotifications();
  assert.ok(btn.classList.contains('is-muted'));
  assert.match(btn.title, /muted.*Live/);

  app.setConn('offline', 'offline');
  assert.equal(text.textContent, 'Offline');
  assert.equal(text.className, 'settings-conn-text is-offline');
  assert.ok(btn.classList.contains('is-danger'));
  assert.ok(!btn.classList.contains('is-live'));
  assert.match(btn.getAttribute('aria-label'), /muted.*Offline/);
  app.toggleNotifications();
  assert.ok(!btn.classList.contains('is-muted'));
  assert.match(btn.title, /Notifications on.*Offline/);
  assert.equal(app.dom.toasts.querySelectorAll('.toast').length, 1);

  app.setConn('reconnecting', 'reconnecting');
  assert.equal(text.textContent, 'Reconnecting…');
  assert.ok(btn.classList.contains('is-warn'));

  delete app.dom.settingsConnText;
  delete app.dom.settingsBtn;
  delete app.dom.toasts;
});

test('question events update the pending map for background threads too', () => {
  reset();
  app.state.currentThreadId = 't2';

  app.handleQuestionEvent('t1', 'question', {
    question: { id: 'q9', threadId: 't1', questions: [{ question: 'Proceed?' }] },
  });
  assert.equal(app.state.pendingQuestions.get('t1')?.id, 'q9');

  app.handleQuestionEvent('t1', 'question_resolved', { toolId: 'q9' });
  assert.equal(app.state.pendingQuestions.has('t1'), false);
});

test('shouldNotifyTurn is false for the visible current thread, true when hidden or background', () => {
  reset();
  const prevHidden = app.document.hidden;
  try {
    app.document.hidden = false;
    app.state.currentThreadId = 't1';
    assert.equal(app.shouldNotifyTurn('t1'), false);
    assert.equal(app.shouldNotifyTurn('t1', { hidden: false, currentId: 't1' }), false);
    assert.equal(app.shouldNotifyTurn('t2'), true);
    assert.equal(app.shouldNotifyTurn('t2', { hidden: false, currentId: 't1' }), true);

    app.document.hidden = true;
    assert.equal(app.shouldNotifyTurn('t1'), true);
    assert.equal(app.shouldNotifyTurn('t1', { hidden: true, currentId: 't1' }), true);

    assert.equal(app.shouldNotifyTurn(''), false);
    assert.equal(app.shouldNotifyTurn('', { hidden: true, currentId: 't1' }), false);
    assert.equal(app.shouldNotifyTurn(null), false);
  } finally {
    app.document.hidden = prevHidden;
  }
});

test('notifyTurnFinished fires only when the user is not looking at the thread', () => {
  reset();
  const prevHidden = app.document.hidden;
  const wasEnabled = app.notificationsEnabled();
  app.state.threads = [thread({ id: 't1' }), thread({ id: 't2', title: 'Background' })];
  try {
    if (!app.notificationsEnabled()) app.toggleNotifications();
    app.document.hidden = false;
    app.state.currentThreadId = 't1';
    assert.equal(app.notifyTurnFinished('t1'), false);
    assert.equal(app.notifyTurnFinished('t1', 'error', 'boom'), false);
    assert.equal(app.notifyTurnFinished('t2'), true);
    assert.equal(app.notifyTurnFinished('t2', 'error', 'boom'), true);

    app.document.hidden = true;
    assert.equal(app.notifyTurnFinished('t1'), true);
    assert.equal(app.notifyTurnFinished(''), false);
  } finally {
    app.document.hidden = prevHidden;
    if (app.notificationsEnabled() !== wasEnabled) app.toggleNotifications();
  }
});

test('notifyTurnFinished stays quiet when notifications are muted', () => {
  reset();
  const prevHidden = app.document.hidden;
  const wasEnabled = app.notificationsEnabled();
  try {
    if (app.notificationsEnabled()) app.toggleNotifications();
    assert.equal(app.notificationsEnabled(), false);
    app.document.hidden = true;
    app.state.currentThreadId = 't1';
    assert.equal(app.shouldNotifyTurn('t2'), true);
    assert.equal(app.notifyTurnFinished('t1'), false);
    assert.equal(app.notifyTurnFinished('t2'), false);
    assert.equal(app.notifyTurnFinished('t2', 'error', 'boom'), false);
  } finally {
    app.document.hidden = prevHidden;
    if (app.notificationsEnabled() !== wasEnabled) app.toggleNotifications();
  }
});

test('notifyTurnFinished does not throw when AudioContext/Notification are absent', () => {
  reset();
  const prevHidden = app.document.hidden;
  const wasEnabled = app.notificationsEnabled();
  app.state.threads = [thread({ id: 't2', title: 'Background' })];
  try {
    if (!app.notificationsEnabled()) app.toggleNotifications();
    /* The harness window has no AudioContext and the sandbox global has no
       Notification; make the absence explicit before exercising the path. */
    delete app.window.AudioContext;
    delete app.window.webkitAudioContext;
    assert.equal(app.window.AudioContext, undefined);
    app.document.hidden = true;
    app.state.currentThreadId = 't1';
    assert.doesNotThrow(() => app.notifyTurnFinished('t2'));
    assert.equal(app.notifyTurnFinished('t2'), true);
    assert.doesNotThrow(() => app.notifyTurnFinished('t2', 'error', 'boom'));
    assert.equal(app.notifyTurnFinished('t2', 'error', 'boom'), true);
  } finally {
    app.document.hidden = prevHidden;
    if (app.notificationsEnabled() !== wasEnabled) app.toggleNotifications();
  }
});
