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
  assert.equal(card.root.querySelector('.subagent-open-inline'), null);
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

  assert.equal(card.root.querySelectorAll('button').length, 1);
  assert.equal(card.root.querySelector('.subagent-open-inline'), null);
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

const click = node => node.dispatch('click', { preventDefault() {}, stopPropagation() {} });

test('running native agents share one split pane and keep the parent turn selected', () => {
  const app = loadApp();
  app.dom.app = app.el('div');
  app.state.currentThreadId = 'parent';
  const turn = app.state.turn = app.createAssistantTurn({ provider: 'acp' });
  const first = app.createSubagentCard({ native: true, title: 'Search' });
  const second = app.createSubagentCard({ native: true, title: 'Review' });
  click(first.root.querySelector('.subagent-head'));
  const pane = () => app.dom.app.querySelector('.agent-pane');
  app.applySubagentCardState(first, { subagentTool: { id: '1', name: 'read_file', summary: 'main.go' } });
  assert.match(textOf(pane()), /main.go/);
  click(second.root.querySelector('.subagent-head'));
  assert.equal(app.dom.app.querySelectorAll('.agent-pane').length, 1);
  assert.match(textOf(pane()), /Review/);
  assert.equal(first.body.parentNode, first.root);
  click(pane().querySelector('.agent-close'));
  assert.equal(pane(), null);
  assert.equal(app.state.currentThreadId, 'parent');
  assert.equal(app.state.turn, turn);
});

test('delegated pane streams child output and loads the final transcript in place', async () => {
  const app = loadApp();
  app.dom.app = app.el('div');
  app.state.currentThreadId = 'parent';
  let content = 'Worker prompt';
  app.setFetch(async () => new Response(JSON.stringify({
    thread: { id: 'child' }, messages: [{ role: 'assistant', content, seq: 1 }],
  })));
  const card = app.createSubagentCard({ childThreadId: 'child', title: 'Worker' });
  click(card.head);
  await new Promise(setImmediate);
  const pane = app.dom.app.querySelector('.agent-pane');
  assert.match(textOf(pane), /Worker prompt/);
  assert.equal(pane.querySelector('.agent-full'), null);
  assert.equal(pane.querySelector('.subagent-name').title, 'Open full chat');
  app.state.liveTurns.set('child', { text: 'In progress', tools: [], subs: [] });
  app.refreshOpenSubagentLive('child');
  app.flushTimers();
  assert.match(textOf(pane), /In progress/);
  app.state.liveTurns.delete('child');
  content = 'Final result';
  app.applySubagentCardState(card, { status: 'running', summary: content });
  app.finishAgentPane('child', 'done');
  await new Promise(setImmediate);
  assert.match(textOf(pane), /Final result/);
  assert.equal(card.summary.hidden, true);
  click(card.head);
  assert.equal(app.dom.app.querySelector('.agent-pane'), null);
  assert.doesNotMatch(textOf(pane), /In progress/);
  assert.equal(app.state.currentThreadId, 'parent');
});

test('switching panes discards a late child snapshot, including its running state', async () => {
  const app = loadApp();
  app.dom.app = app.el('div');
  app.dom.subagentBar = app.el('div');
  app.state.currentThreadId = 'parent';
  let resolve;
  app.setFetch(() => new Promise(done => { resolve = done; }));
  app.renderSubagentBar([{ id: 'child', title: 'Worker', status: 'running' }]);
  click(app.dom.subagentBar.querySelector('.bar-card'));
  const next = app.createSubagentCard({ native: true, title: 'Reviewer' });
  click(next.root.querySelector('.subagent-head'));
  resolve(new Response(JSON.stringify({
    thread: { id: 'child', status: 'running' }, activeTurn: { text: 'Late response' },
  })));
  await new Promise(setImmediate);
  assert.equal(app.state.liveTurns.has('child'), false);
  assert.equal(app.state.subagentStreams.has('child'), false);
  assert.match(textOf(app.dom.app.querySelector('.agent-pane')), /Reviewer/);
});

test('clicking a completed mirrored task opens its split pane even with an empty summary', async () => {
  const app = loadApp();
  app.dom.app = app.el('div');
  app.state.currentThreadId = 'parent';
  app.setFetch(async () => new Response(JSON.stringify({ messages: [] })));
  const message = app.renderMessage({
    role: 'system',
    content: JSON.stringify({
      kind: 'subagent', taskId: UUID, childThreadId: 'child', title: '/root/count_ui_files',
      status: 'done', summary: '',
    }),
  });
  click(message.querySelector('.subagent-head'));
  await new Promise(setImmediate);
  const pane = app.dom.app.querySelector('.agent-pane');
  assert.match(textOf(pane), /count_ui_files/);
  assert.match(textOf(pane), /no messages yet/);
  assert.equal(app.state.currentThreadId, 'parent');
});

function setupSubagentSidebar(app, extraThreads = []) {
  app.dom.app = app.el('div');
  app.dom.threadList = app.document.createElement('ul');
  app.dom.threadEmpty = app.document.createElement('p');
  app.dom.resolvedFoot = app.document.createElement('div');
  app.dom.resolvedFoot.hidden = true;
  app.dom.resolvedPop = app.document.createElement('div');
  app.dom.resolvedPop.hidden = true;
  app.dom.resolvedList = app.document.createElement('ul');
  app.dom.subagentBar = app.el('div', 'subagent-bar');
  app.state.threads = [
    { id: 'parent', title: 'Parent', cwd: '/tmp', status: 'idle', resolved: false, updatedAt: 1 },
    ...extraThreads,
  ];
  app.state.currentThreadId = 'parent';
  app.state.currentThread = { id: 'parent', title: 'Parent', cwd: '/tmp', status: 'idle' };
  app.state.currentChildren = [];
  app.state.runningThreads.clear();
  app.state.pendingQuestions.clear();
  app.state.showResolved = false;
  app.state.liveTurns.clear();
  app.state.turn = null;
  app.renderThreads();
}

function sidebarRow(app, threadId) {
  return app.dom.threadList.querySelectorAll('.thread-row')
    .find((row) => row.querySelector('.thread-open')?.dataset.id === threadId);
}

test('repeated running subagent updates do not rebuild the sidebar or close an open row menu', () => {
  const app = loadApp();
  setupSubagentSidebar(app);
  const turn = app.state.turn = app.createAssistantTurn({ provider: 'acp' });
  const update = (status, summary = '') => ({
    toolId: 'task-1', toolName: 'Worker', childThreadId: 'child-1', status, summary,
  });

  app.handleSubagentUpdate(turn, update('running', 'starting'));
  const row = sidebarRow(app, 'parent');
  assert.ok(row);
  assert.equal(row.classList.contains('is-running'), true);

  app.openThreadMenu('parent', row.querySelector('.thread-menu-btn'));
  const menu = app.document.body.querySelector('.thread-menu');
  assert.ok(menu);

  for (let i = 0; i < 5; i += 1) {
    app.handleSubagentUpdate(turn, update('running', `progress ${i}`));
  }
  assert.equal(sidebarRow(app, 'parent'), row);
  assert.equal(app.document.body.querySelector('.thread-menu'), menu);
  assert.equal(menu.parentNode, app.document.body);

  app.handleSubagentUpdate(turn, update('done', 'finished'));
  const nextRow = sidebarRow(app, 'parent');
  assert.notEqual(nextRow, row);
  assert.equal(nextRow.classList.contains('is-running'), false);
  assert.equal(app.document.body.querySelector('.thread-menu'), null);
});

test('background subagent progress updates only re-render the sidebar when running state flips', () => {
  const app = loadApp();
  setupSubagentSidebar(app, [
    { id: 'bg', title: 'Background', cwd: '/tmp', status: 'idle', resolved: false, updatedAt: 2 },
  ]);
  const live = app.newLiveTurn('bg');
  app.state.liveTurns.set('bg', live);
  const send = (status, summary = '') => {
    const event = {
      type: 'subagent_update',
      threadId: 'bg',
      toolId: 'task-bg',
      toolName: 'Worker',
      childThreadId: 'child-bg',
      status,
      summary,
    };
    app.applyLiveEvent(live, event);
    app.handleBackgroundStreamEvent('bg', event);
  };

  send('running', 'starting');
  const row = sidebarRow(app, 'bg');
  assert.ok(row);
  app.openThreadMenu('bg', row.querySelector('.thread-menu-btn'));
  const menu = app.document.body.querySelector('.thread-menu');
  assert.ok(menu);

  send('running', 'tick 1');
  send('running', 'tick 2');
  assert.equal(sidebarRow(app, 'bg'), row);
  assert.equal(app.document.body.querySelector('.thread-menu'), menu);

  send('done', 'finished');
  assert.notEqual(sidebarRow(app, 'bg'), row);
  assert.equal(app.document.body.querySelector('.thread-menu'), null);
});

test('renderLiveInline keeps completed markdown blocks and thought state across streaming updates', () => {
  const app = loadApp();
  const container = app.el('div');
  const live = {
    text: '# Title\n\nFirst paragraph.\n\nSecond paragraph',
    thought: 'Thinking',
    tools: [{ id: 'tool-1', name: 'read_file', status: 'running', summary: 'README.md' }],
    subs: [],
  };

  app.renderLiveInline(container, live);
  const body = container.querySelector('.subagent-live-body');
  const md = container.querySelector('.md');
  const heading = md.querySelector('h1');
  const firstParagraph = md.querySelectorAll('p')[0];
  const thought = container.querySelector('.thought');
  const tool = container.querySelector('.tool-pill');
  assert.ok(body && md && heading && firstParagraph && thought && tool);
  thought.open = true;

  live.text += ' keeps streaming';
  live.thought += ' more';
  live.tools[0] = { id: 'tool-1', name: 'read_file', status: 'done', summary: 'README.md done' };
  app.renderLiveInline(container, live);

  assert.equal(container.querySelector('.subagent-live-body'), body);
  assert.equal(container.querySelector('.md'), md);
  assert.equal(md.querySelector('h1'), heading);
  assert.equal(md.querySelectorAll('p')[0], firstParagraph);
  assert.equal(container.querySelector('.thought'), thought);
  assert.equal(thought.open, true);
  assert.match(textOf(md), /Second paragraph keeps streaming/);
  assert.match(textOf(thought), /Thinking more/);
  assert.equal(container.querySelector('.tool-pill'), tool);
  assert.equal(tool.classList.contains('is-done'), true);
  assert.match(textOf(tool), /README\.md done/);

  app.renderLiveInline(container, null);
  assert.equal(container.childNodes.length, 0);
});
