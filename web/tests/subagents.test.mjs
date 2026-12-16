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

test('agent trigger remains available throughout the parent turn', () => {
  const app = loadApp();
  app.dom.subagentBar = app.el('div', 'subagent-bar');
  app.state.currentThreadId = 't1';
  const turn = app.createAssistantTurn({ provider: 'acp', model: 'gemini' });
  app.state.turn = turn;

  app.renderSubagentBar([{ id: 'c1', title: 'Worker', status: 'running' }]);
  assert.equal(app.dom.subagentBar.hidden, false);
  assert.equal(turn.root.querySelector('.subagent-card'), null);

  turn.finished = true;
  app.renderSubagentBar([{ id: 'c1', title: 'Worker', status: 'running' }]);
  assert.equal(app.dom.subagentBar.hidden, false);
});

const click = node => node.dispatch('click', { preventDefault() {}, stopPropagation() {} });

test('running native agents share one drawer and keep the parent turn selected', () => {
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
  app.toggleAgentDrawer();
  click(app.dom.app.querySelector('.subagent-head'));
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

test('clicking a completed mirrored task opens its drawer even with an empty summary', async () => {
  const app = loadApp();
  app.dom.app = app.el('div');
  app.state.currentThreadId = 'parent';
  app.setFetch(async () => new Response(JSON.stringify({ messages: [] })));
  app.dom.messagesInner = app.el('div');
  app.dom.subagentBar = app.el('button');
  app.renderMessages([{
    role: 'system',
    content: JSON.stringify({
      kind: 'subagent', taskId: UUID, childThreadId: 'child', title: '/root/count_ui_files',
      status: 'done', summary: '',
    }),
  }]);
  assert.equal(app.dom.messagesInner.querySelector('.subagent-head'), null);
  app.renderSubagentBar();
  app.toggleAgentDrawer();
  click(app.dom.app.querySelector('.subagent-head'));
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

  app.handleSubagentUpdate(update('running', 'starting'));
  const row = sidebarRow(app, 'parent');
  assert.ok(row);
  assert.equal(row.classList.contains('is-running'), true);

  app.openThreadMenu('parent', row.querySelector('.thread-menu-btn'));
  const menu = app.document.body.querySelector('.thread-menu');
  assert.ok(menu);

  for (let i = 0; i < 5; i += 1) {
    app.handleSubagentUpdate(update('running', `progress ${i}`));
  }
  assert.equal(sidebarRow(app, 'parent'), row);
  assert.equal(app.document.body.querySelector('.thread-menu'), menu);
  assert.equal(menu.parentNode, app.document.body);

  app.handleSubagentUpdate(update('done', 'finished'));
  const nextRow = sidebarRow(app, 'parent');
  assert.notEqual(nextRow, row);
  assert.equal(nextRow.classList.contains('is-running'), false);
  // The row was rebuilt, but the thread is unchanged: the open menu stays.
  assert.equal(app.document.body.querySelector('.thread-menu'), menu);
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
  assert.equal(app.document.body.querySelector('.thread-menu'), menu);
});

test('a sidebar refresh keeps an open row menu unless its thread is gone or flipped resolved', () => {
  const app = loadApp();
  setupSubagentSidebar(app, [
    { id: 'a', title: 'Alpha', cwd: '/tmp', status: 'idle', resolved: false, updatedAt: 2 },
    { id: 'b', title: 'Beta', cwd: '/tmp', status: 'idle', resolved: false, updatedAt: 1 },
  ]);
  const menuFor = (id) => {
    app.openThreadMenu(id, sidebarRow(app, id).querySelector('.thread-menu-btn'));
    return app.document.body.querySelector('.thread-menu');
  };
  const open = () => app.document.body.querySelector('.thread-menu');

  // Unrelated updates (a title, another thread) keep the menu.
  const menu = menuFor('a');
  app.state.threads = app.state.threads.map((t) => (t.id === 'a' ? { ...t, title: 'Alpha 2' } : t));
  app.renderThreads();
  assert.equal(open(), menu);
  app.state.threads = app.state.threads.map((t) => (t.id === 'b' ? { ...t, resolved: true } : t));
  app.renderThreads();
  assert.equal(open(), menu);

  // Its own resolved state flipping makes Resolve/Reopen stale: close.
  app.state.threads = app.state.threads.map((t) => (t.id === 'a' ? { ...t, resolved: true } : t));
  app.renderThreads();
  assert.equal(open(), null);

  // The thread disappearing closes it too.
  app.openThreadMenu('a', null);
  assert.ok(open());
  app.state.threads = app.state.threads.filter((t) => t.id !== 'a');
  app.renderThreads();
  assert.equal(open(), null);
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

test('drawer hides truncated tail summaries once full transcript or live content exists', async () => {
  const app = loadApp();
  app.dom.app = app.el('div');
  app.state.currentThreadId = 'parent';
  const longReply = `# Summary\n\n${'A'.repeat(400)}`;
  const truncated = longReply.slice(-280);
  app.setFetch(async () => new Response(JSON.stringify({
    thread: { id: 'child', provider: 'opencode' },
    messages: [
      { role: 'user', content: 'Do the work', seq: 1 },
      { role: 'assistant', content: longReply, seq: 2 },
    ],
  })));
  const card = app.createSubagentCard({
    taskId: 'task-truncated',
    childThreadId: 'child',
    title: 'Worker',
    status: 'done',
    summary: truncated,
  });
  assert.equal(card.summary.hidden, false);
  assert.equal(card.summary.classList.contains('is-truncated'), true);

  click(card.head);
  await new Promise(setImmediate);
  const pane = app.dom.app.querySelector('.agent-pane');
  const messages = pane.querySelector('.subagent-messages');
  assert.ok(messages);
  assert.ok(messages.querySelector('.msg-assistant'));
  assert.equal(card.summary.hidden, true);

  const liveCard = app.createSubagentCard({
    taskId: 'task-live',
    childThreadId: 'child-live',
    title: 'Streamer',
    status: 'done',
    summary: truncated,
  });
  app.setFetch(async () => new Response(JSON.stringify({
    thread: { id: 'child-live', provider: 'opencode' },
    messages: [],
  })));
  app.state.liveTurns.set('child-live', {
    text: '# Live output\n\nStill streaming',
    thought: '',
    tools: [],
    subs: [],
  });
  click(liveCard.head);
  await new Promise(setImmediate);
  const livePane = app.dom.app.querySelector('.agent-pane');
  assert.ok(livePane.querySelector('.subagent-live-body'));
  assert.ok(livePane.querySelector('.subagent-live-body').querySelector('.md'));
  assert.equal(liveCard.summary.hidden, true);

  app.state.liveTurns.delete('child-live');
  app.refreshOpenSubagentLive('child-live');
  app.flushTimers();
  assert.equal(liveCard.summary.hidden, false);
});

test('truncated fallback summaries repair a stray fence instead of swallowing markdown', () => {
  const app = loadApp();
  const broken = `${'x'.repeat(300)}\n\`\`\`\nAfter **bold**`;
  const card = app.createSubagentCard({
    taskId: 'task-fence',
    childThreadId: 'child',
    title: 'Worker',
    status: 'done',
    summary: broken,
  });
  assert.equal(card.summary.hidden, false);
  assert.equal(card.summary.querySelectorAll('.code-block').length, 0);
  assert.equal(textOf(card.summary.querySelector('strong')), 'bold');
});

test('subagent drawer batches consecutive persisted tool messages like the main chat', async () => {
  const app = loadApp();
  app.dom.app = app.el('div');
  app.state.currentThreadId = 'parent';
  app.setFetch(async () => new Response(JSON.stringify({
    thread: { id: 'child', provider: 'opencode' },
    messages: [
      { role: 'user', content: 'Inspect files', seq: 1 },
      { role: 'tool_summary', content: 'read_file: a.go', seq: 2 },
      { role: 'tool_summary', content: 'read_file: b.go', seq: 3 },
      { role: 'tool', content: 'grep: needle', seq: 4 },
      { role: 'assistant', content: 'Done', seq: 5 },
      { role: 'tool_summary', content: 'edit_file: c.go', seq: 6 },
    ],
  })));
  const card = app.createSubagentCard({
    taskId: 'task-batch',
    childThreadId: 'child',
    title: 'Worker',
    status: 'done',
  });

  click(card.head);
  await new Promise(setImmediate);
  const pane = app.dom.app.querySelector('.agent-pane');
  const wrap = pane.querySelector('.subagent-messages');
  assert.ok(wrap);
  const groups = wrap.children.filter((node) => node.classList.contains('tool-group'));
  assert.equal(groups.length, 2);
  assert.equal(wrap.querySelectorAll('.msg-user').length, 1);
  assert.equal(wrap.querySelectorAll('.msg-assistant').length, 1);
  assert.equal(wrap.querySelectorAll('.msg').length, 2);
  assert.equal(groups[0].querySelectorAll('.msg').length, 0);

  const first = groups[0];
  assert.equal(first.querySelectorAll('.tool-row-static').length, 3);
  assert.match(textOf(first), /Read ×2/);
  assert.match(textOf(first), /Searched/);
  assert.match(textOf(first), /needle/);
  assert.match(textOf(first), /Read 2 files · 1 search/);

  const second = groups[1];
  assert.equal(second.querySelectorAll('.tool-row-static').length, 1);
  assert.match(textOf(second), /Edited c\.go/);
});

test('persisted subagent messages render markdown with main-chat structure', async () => {
  const app = loadApp();
  app.dom.app = app.el('div');
  app.state.currentThreadId = 'parent';
  const markdown = [
    '# Report',
    '',
    '- first',
    '- second',
    '',
    '| Name | Value |',
    '| --- | --- |',
    '| one | `inline` |',
    '',
    '> quoted line',
    '',
    'See [timeline](web/js/timeline.js) and **bold**.',
    '',
    '```js',
    'const answer = 42;',
    '```',
  ].join('\n');
  app.setFetch(async () => new Response(JSON.stringify({
    thread: { id: 'child', provider: 'opencode' },
    messages: [
      { role: 'user', content: 'Prompt **bold**', seq: 1 },
      { role: 'assistant', content: markdown, seq: 2 },
    ],
  })));
  const card = app.createSubagentCard({
    taskId: 'task-md',
    childThreadId: 'child',
    title: 'Worker',
    status: 'done',
  });

  click(card.head);
  await new Promise(setImmediate);
  const pane = app.dom.app.querySelector('.agent-pane');
  const messages = pane.querySelector('.subagent-messages');
  const userBody = messages.querySelector('.msg-user').querySelector('.md');
  assert.equal(textOf(userBody.querySelector('strong')), 'bold');
  const assistant = messages.querySelector('.msg-assistant');
  const md = assistant.querySelector('.md');
  assert.ok(md);
  assert.equal(textOf(md.querySelector('h1')), 'Report');
  assert.equal(md.querySelectorAll('li').length, 2);
  assert.ok(md.querySelector('.md-table-wrap').querySelector('th'));
  assert.equal(md.querySelectorAll('.inline-code').length, 1);
  assert.ok(md.querySelector('blockquote'));
  assert.equal(md.querySelector('a.md-file-link').dataset.openTarget, 'web/js/timeline.js');
  assert.equal(textOf(md.querySelector('strong')), 'bold');
  assert.ok(md.querySelector('.code-block').querySelector('pre').querySelector('code'));
});

test('live subagent drawer matches main-chat markdown and grouped tools', () => {
  const app = loadApp();
  app.dom.app = app.el('div');
  app.state.currentThreadId = 'parent';
  app.setFetch(() => new Promise(() => {}));
  const summary = `${'s'.repeat(300)}`;
  const card = app.createSubagentCard({
    taskId: 'task-live-md',
    childThreadId: 'child',
    title: 'Worker',
    status: 'done',
    summary,
  });
  click(card.head);
  const pane = app.dom.app.querySelector('.agent-pane');
  const live = {
    text: [
      '# Live Heading',
      '',
      '- alpha',
      '- beta',
      '',
      '| Name | Value |',
      '| --- | --- |',
      '| one | `code` |',
      '',
      '> quoted text',
      '',
      'See [timeline](web/js/timeline.js).',
      '',
      '```js',
      'const answer = 42;',
      '```',
    ].join('\n'),
    thought: 'Planning',
    tools: [
      { id: 'tool-1', name: 'read_file', status: 'running', summary: 'a.go' },
      { id: 'tool-2', name: 'read_file', status: 'done', summary: 'b.go' },
    ],
    subs: [],
  };
  app.state.liveTurns.set('child', live);
  app.refreshOpenSubagentLive('child');
  app.flushTimers();

  const liveRoot = pane.querySelector('.subagent-live-body');
  assert.ok(liveRoot);
  assert.equal(card.summary.hidden, true);
  const thoughtEl = liveRoot.querySelector('.thought');
  assert.ok(thoughtEl);
  assert.equal(textOf(thoughtEl.querySelector('.thought-body')), '');
  thoughtEl.open = true;
  thoughtEl.dispatch('toggle');
  assert.match(textOf(thoughtEl), /Planning/);
  const md = liveRoot.querySelector('.md');
  const heading = md.querySelector('h1');
  assert.equal(textOf(heading), 'Live Heading');
  assert.equal(md.querySelectorAll('li').length, 2);
  assert.ok(md.querySelector('.md-table-wrap').querySelector('th'));
  assert.equal(md.querySelectorAll('.inline-code').length, 1);
  assert.ok(md.querySelector('blockquote'));
  assert.equal(md.querySelector('a.md-file-link').dataset.openTarget, 'web/js/timeline.js');
  assert.ok(md.querySelector('.code-block').querySelector('pre').querySelector('code'));

  const group = liveRoot.querySelector('.tool-group');
  assert.ok(group);
  assert.equal(group.querySelectorAll('.tool-pill').length, 2);
  assert.match(textOf(group), /Read ×2/);
  const tool = group.querySelector('.tool-pill');
  assert.equal(tool.classList.contains('is-running'), true);

  live.text += '\n\nFinal **tail**';
  live.tools[0] = { id: 'tool-1', name: 'read_file', status: 'done', summary: 'a.go done' };
  app.refreshOpenSubagentLive('child');
  app.flushTimers();
  assert.equal(md.querySelector('h1'), heading);
  assert.equal(textOf(md.querySelector('strong')).endsWith('tail'), true);
  assert.equal(liveRoot.querySelector('.tool-pill'), tool);
  assert.equal(tool.classList.contains('is-done'), true);
  assert.match(textOf(tool), /a\.go done/);
});

test('late agent updates leave the idle parent idle and preserve drawer row identity', () => {
  const app = loadApp();
  setupSubagentSidebar(app);
  const update = { type: 'subagent_update', toolId: 'a', childThreadId: 'child', toolName: 'Review', startedAt: 1700000000000 };
  app.routeStreamEvent('parent', { ...update, status: 'running' });
  app.toggleAgentDrawer();
  const row = app.dom.app.querySelector('.subagent-head');
  app.routeStreamEvent('parent', { ...update, status: 'done', finishedAt: 1700000065000 });
  assert.equal(app.dom.app.querySelector('.subagent-head'), row);
  assert.equal(row.querySelector('.run-duration').textContent, '1m 05s');
  assert.equal(app.state.liveTurns.has('parent'), false);
  assert.equal(app.state.runningThreads.has('parent'), false);
  assert.equal(app.state.turn, null);
});

test('pagination backfills an older persisted card finish time without a children argument', () => {
  const app = loadApp();
  app.dom.app = app.el('div');
  app.dom.messagesInner = app.el('div');
  app.dom.subagentBar = app.el('button');
  app.state.currentThreadId = 'parent';
  app.state.liveTurns.clear();
  const startedAt = 1700000000000;
  const updatedAt = 1700000065000;

  /* An older persisted payload predates finishedAt, so the card is created
     with Date.now() as its finish time and must be corrected later. */
  app.renderMessages([{
    role: 'system',
    content: JSON.stringify({
      kind: 'subagent',
      taskId: 'task-old',
      childThreadId: 'child-old',
      title: 'Old worker',
      status: 'done',
      startedAt,
    }),
  }]);

  /* "Load earlier messages" refreshes state.currentChildren and then calls
     renderSubagentBar() with no arguments. */
  app.state.currentChildren = [{ id: 'child-old', title: 'Old worker', status: 'done', updatedAt }];
  app.renderSubagentBar();
  app.toggleAgentDrawer();

  const duration = app.dom.app.querySelector('.run-duration');
  assert.equal(duration.textContent, '1m 05s');
});

/* The harness stubs setInterval, so reach the loaded app's own realm to record
   whether the agent drawer asked for a 1 Hz ticker. */
function clockSpy(app) {
  const realm = app.renderSubagentBar.constructor('return globalThis')();
  const active = new Map();
  let next = 0;
  realm.setInterval = (fn) => {
    const id = ++next;
    active.set(id, fn);
    return id;
  };
  realm.clearInterval = (id) => { active.delete(id); };
  return {
    count: () => active.size,
    clock: app.renderSubagentBar.constructor('return agentClock'),
    tick: () => { for (const fn of [...active.values()]) fn(); },
  };
}

test('the agent clock only runs while a displayed subagent is still running', () => {
  const app = loadApp();
  setupSubagentSidebar(app);
  const spy = clockSpy(app);
  const update = (extra) => ({
    type: 'subagent_update',
    toolId: 'a',
    childThreadId: 'child-a',
    toolName: 'Runner',
    startedAt: 1700000000000,
    ...extra,
  });

  app.routeStreamEvent('parent', update({ status: 'running' }));
  app.toggleAgentDrawer();
  assert.equal(spy.count(), 1);
  assert.ok(spy.clock() > 0);

  /* A finished sibling shares the existing ticker instead of adding one. */
  app.routeStreamEvent('parent', update({
    toolId: 'b', childThreadId: 'child-b', toolName: 'Done',
    status: 'done', finishedAt: 1700000065000,
  }));
  assert.equal(spy.count(), 1);
  spy.tick();
  assert.equal(spy.count(), 1);

  /* Once every displayed card is done, the interval is cleared. */
  app.routeStreamEvent('parent', update({ status: 'done', finishedAt: 1700000065000 }));
  assert.equal(spy.count(), 0);
  assert.equal(spy.clock(), 0);

  /* A new running subagent restarts it while the drawer stays open. */
  app.routeStreamEvent('parent', update({
    toolId: 'c', childThreadId: 'child-c', toolName: 'Next',
    status: 'running', startedAt: 1700000100000,
  }));
  assert.equal(spy.count(), 1);
  assert.ok(spy.clock() > 0);

  /* Closing stops it; reopening starts a fresh one instead of inheriting a
     stale handle. */
  app.toggleAgentDrawer();
  assert.equal(spy.count(), 0);
  assert.equal(spy.clock(), 0);
  app.toggleAgentDrawer();
  assert.equal(spy.count(), 1);
});

test('Codex delegation tools do not break a paragraph or hide other MCP calls', () => {
  const app = loadApp();
  const turn = app.createAssistantTurn({ provider: 'codex' });
  app.appendTurnText(turn, 'Before');
  const first = turn.textEl;
  app.handleToolStart(turn, { toolName: 'call_mcp_tool', summary: 'acp-connector/delegate_task', toolId: 'a' });
  app.handleToolEnd(turn, { toolId: 'a', status: 'completed' });
  app.appendTurnText(turn, ' after');
  assert.equal(turn.textEl, first);
  assert.equal(turn.tools.size, 0);
  // The current MCP server name is hidden the same way as the pre-rename one.
  app.handleToolStart(turn, { toolName: 'call_mcp_tool', summary: 'ramen/delegate_task', toolId: 'r' });
  app.handleToolEnd(turn, { toolId: 'r', status: 'completed' });
  app.handleToolStart(turn, { toolName: 'mcp__ramen__wait_tasks', toolId: 'w' });
  app.handleToolEnd(turn, { toolId: 'w', status: 'completed' });
  assert.equal(turn.tools.size, 0);
  app.handleToolStart(turn, { toolName: 'call_mcp_tool', summary: 'other/read', toolId: 'b' });
  assert.equal(turn.tools.size, 1);
});
