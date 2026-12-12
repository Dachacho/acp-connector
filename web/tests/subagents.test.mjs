import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp, textOf } from './harness.mjs';

const UUID = '123e4567-e89b-12d3-a456-426614174000';

test('normalizes native subagent snapshots with tool activity', () => {
  const app = loadApp();
  const turn = app.normalizeActiveTurn({
    subagents: [{
      taskId: UUID,
      title: 'Explorer',
      status: 'running',
      summary: 'mapping the repo',
      native: true,
      tools: [
        { id: 'call_1', name: 'read_file', status: 'completed', summary: 'README.md' },
      ],
    }],
  });

  assert.equal(turn.subs.length, 1);
  const sub = turn.subs[0];
  assert.equal(sub.native, true);
  assert.equal(sub.taskId, UUID);
  assert.equal(sub.tools.length, 1);
  assert.equal(sub.tools[0].id, 'call_1');
  assert.equal(sub.tools[0].status, 'completed');
});

test('merges subagentTool updates by call id and caps the list', () => {
  const app = loadApp();
  let tools = app.mergeActiveTools([], {
    id: 'call_1', name: 'read_file', status: 'running', summary: 'README.md',
  });
  tools = app.mergeActiveTools(tools, {
    id: 'call_1', name: 'read_file', status: 'completed', summary: 'contents',
  });

  assert.equal(tools.length, 1);
  assert.equal(tools[0].status, 'completed');
  assert.equal(tools[0].summary, 'contents');

  for (let i = 0; i < 60; i += 1) {
    tools = app.mergeActiveTools(tools, { id: `c${i}`, name: 'grep', status: 'running' });
  }
  assert.equal(tools.length, 50);
  assert.equal(tools[tools.length - 1].id, 'c59');
});

test('applyLiveEvent groups native subagent tool updates', () => {
  const app = loadApp();
  const live = app.newLiveTurn('t1');

  app.applyLiveEvent(live, {
    type: 'subagent_update',
    toolId: UUID,
    toolName: 'Explorer',
    status: 'running',
    native: true,
    summary: 'read_file: README.md',
    subagentTool: { id: 'call_1', name: 'read_file', status: 'in_progress', summary: 'README.md' },
  });
  app.applyLiveEvent(live, {
    type: 'subagent_update',
    toolId: UUID,
    toolName: 'Explorer',
    status: 'running',
    native: true,
    subagentTool: { id: 'call_1', name: 'read_file', status: 'completed', summary: 'contents' },
  });

  assert.equal(live.subs.length, 1);
  assert.equal(live.subs[0].native, true);
  assert.equal(live.subs[0].tools.length, 1);
  assert.equal(live.subs[0].tools[0].status, 'completed');
  assert.equal(live.subs[0].tools[0].summary, 'contents');
});

test('native subagents count as running in the sidebar', () => {
  const app = loadApp();
  const live = app.newLiveTurn('t1');
  app.applyLiveEvent(live, {
    type: 'subagent_update',
    toolId: UUID,
    toolName: 'Explorer',
    status: 'running',
    native: true,
  });
  app.state.liveTurns.set('t1', live);

  assert.equal(app.runningSubagentsFor('t1').length, 1);

  app.applyLiveEvent(live, {
    type: 'subagent_update',
    toolId: UUID,
    toolName: 'Explorer',
    status: 'done',
    native: true,
  });
  assert.equal(app.runningSubagentsFor('t1').length, 0);
});

test('native cards hide open-chat affordances and render read-only tools', () => {
  const app = loadApp();
  const card = app.createSubagentCard({
    taskId: UUID,
    title: 'Explorer',
    native: true,
    tools: [{ id: 'call_1', name: 'read_file', status: 'completed', summary: 'README.md' }],
  });

  assert.equal(card.native, true);
  assert.equal(card.root.querySelector('.subagent-open-btn'), null);
  assert.equal(card.root.querySelector('.subagent-actions'), null);
  assert.equal(card.inlineOpen.hidden, true);
  assert.equal(card.root.querySelector('.subagent-dot'), null);
  assert.equal(textOf(card.badge), 'running');
  const text = textOf(card.toolsWrap);
  assert.match(text, /read_file/);
  assert.match(text, /README\.md/);
});

test('delegated subagent cards keep only the header Open action and render markdown summary safely', () => {
  const app = loadApp();
  const card = app.createSubagentCard({
    taskId: 'task-1',
    childThreadId: 'child-1',
    title: 'Worker',
    status: 'done',
    summary: 'Updated **sidebar** and `web/js/timeline.js` <script>alert(1)</script>',
  });

  assert.equal(card.inlineOpen.hidden, false);
  assert.equal(textOf(card.inlineOpen), 'Open →');
  assert.equal(card.root.querySelector('.subagent-open-btn'), null);
  assert.equal(card.root.querySelector('.subagent-actions'), null);
  assert.equal(card.root.querySelector('.subagent-open'), null);

  assert.equal(card.summary.classList.contains('md'), true);
  assert.equal(card.summary.querySelectorAll('strong').length, 1);
  assert.equal(textOf(card.summary.querySelector('strong')), 'sidebar');
  assert.equal(card.summary.querySelectorAll('code').length, 1);
  assert.equal(textOf(card.summary.querySelector('code')), 'web/js/timeline.js');
  assert.equal(card.summary.querySelector('script'), null);
  assert.doesNotMatch(textOf(card.summary), /\*\*sidebar\*\*/);
});

test('renderSubagentBar hides duplicate bar when active turn wait banner is active', () => {
  const app = loadApp();
  app.dom.subagentBar = app.el('div', 'subagent-bar');
  app.state.currentThreadId = 't1';
  const turn = app.createAssistantTurn({ provider: 'acp', model: 'gemini' });
  app.state.turn = turn;

  app.renderSubagentBar([{ id: 'c1', title: 'Worker', status: 'running' }]);
  assert.equal(app.dom.subagentBar.hidden, true);

  turn.finished = true;
  app.renderSubagentBar([{ id: 'c1', title: 'Worker', status: 'running' }]);
  assert.equal(app.dom.subagentBar.hidden, false);
});
