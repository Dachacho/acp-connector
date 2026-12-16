import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp } from './harness.mjs';

const toolApp = loadApp();
const { summarizeTools } = toolApp;

const tool = (name, detail = '', state) => ({ name, detail, state });

test('summarizeTools keeps the single-tool describeTool wording', () => {
  assert.equal(typeof summarizeTools, 'function');
  assert.equal(
    summarizeTools([tool('read_file', 'web/js/state.js')]),
    'Read web/js/state.js',
  );
  assert.equal(summarizeTools([tool('bash', 'npm test')]), 'Ran npm test');
});

test('summarizeTools uses fixed bucket order and combines edited + wrote', () => {
  assert.equal(
    summarizeTools([
      tool('bash', 'npm test'),
      tool('bash', 'npm run build'),
      tool('read_file', 'a.txt'),
      tool('read', 'b.txt'),
      tool('view_file', 'c.txt'),
      tool('edit_file', 'a.txt'),
      tool('write_file', 'b.txt'),
      tool('write', 'c.txt'),
    ]),
    'Read 3 files · edited 3 files · ran 2 commands',
  );
});

test('summarizeTools uses singular wording for a count of one', () => {
  assert.equal(
    summarizeTools([tool('read_file', 'a.txt'), tool('bash', 'npm test')]),
    'Read 1 file · ran 1 command',
  );
  assert.equal(
    summarizeTools([tool('grep_search', 'todo'), tool('list_dir', 'web/js')]),
    '1 search · listed 1 folder',
  );
  assert.equal(
    summarizeTools([tool('edit_file', 'a.txt'), tool('frobnicate', 'x')]),
    'Edited 1 file · 1 other tool',
  );
});

test('summarizeTools uses plural wording for counts above one', () => {
  assert.equal(
    summarizeTools([tool('grep', 'a'), tool('grep', 'b')]),
    '2 searches',
  );
  assert.equal(
    summarizeTools([tool('list_dir', 'a'), tool('ls', 'b')]),
    'Listed 2 folders',
  );
  assert.equal(
    summarizeTools([tool('search_web', 'a'), tool('web_search', 'b')]),
    '2 web searches',
  );
  assert.equal(
    summarizeTools([tool('delegate_task', 'a'), tool('delegate_task', 'b')]),
    'Delegated 2 tasks',
  );
  assert.equal(
    summarizeTools([tool('frobnicate', 'a'), tool('custom_tool', 'b')]),
    '2 other tools',
  );
});

test('summarizeTools shows at most three buckets and appends remaining calls', () => {
  assert.equal(
    summarizeTools([
      tool('read_file', 'a.txt'),
      tool('read_file', 'b.txt'),
      tool('edit_file', 'a.txt'),
      tool('bash', 'one'),
      tool('bash', 'two'),
      tool('bash', 'three'),
      tool('grep', 'a'),
      tool('grep', 'b'),
      tool('grep', 'c'),
      tool('grep', 'd'),
      tool('list_dir', 'a'),
      tool('list_dir', 'b'),
      tool('list_dir', 'c'),
      tool('list_dir', 'd'),
      tool('list_dir', 'e'),
    ]),
    'Read 2 files · edited 1 file · ran 3 commands · +9 more',
  );
});

test('summarizeTools appends a failed count suffix', () => {
  assert.equal(
    summarizeTools([
      tool('read_file', 'a.txt'),
      tool('read_file', 'b.txt', 'failed'),
      tool('bash', 'npm test', 'done'),
    ]),
    'Read 2 files · ran 1 command · 1 failed',
  );
  assert.equal(
    summarizeTools([
      tool('bash', 'one', 'failed'),
      tool('bash', 'two', 'failed'),
    ]),
    'Ran 2 commands · 2 failed',
  );
});

test('failed tool calls keep the group calm and done while the pill stays subtly failed', () => {
  const group = toolApp.renderPersistedToolGroup([
    { content: 'bash: npm test', state: 'failed' },
  ]);
  assert.equal(group.className, 'tool-group is-done');
  assert.equal(group.classList.contains('is-failed'), false);
  assert.equal(group.querySelector('.tool-group-label').textContent, 'Ran npm test · 1 failed');
  const row = group.querySelector('.tool-row-static');
  assert.ok(row.classList.contains('is-failed'));

  const mixed = toolApp.renderPersistedToolGroup([
    { content: 'bash: one', state: 'failed' },
    { content: 'bash: two', state: 'done' },
  ]);
  assert.equal(mixed.className, 'tool-group is-done');
  assert.equal(mixed.classList.contains('is-failed'), false);
  assert.ok(mixed.querySelector('.tool-run').classList.contains('is-failed'));
});

test('summarizeTools buckets unknown tool names as other', () => {
  assert.equal(
    summarizeTools([
      tool('frobnicate', 'x'),
      tool('custom_tool', 'y'),
      tool('read_file', 'a.txt'),
    ]),
    'Read 1 file · 2 other tools',
  );
});

test('live tool group merges consecutive runs and keeps pill references', () => {
  const turn = toolApp.createAssistantTurn({ provider: 'opencode', model: 'deepseek' });

  toolApp.handleToolStart(turn, { toolId: 't1', toolName: 'read_file', summary: 'a.txt' });
  toolApp.handleToolEnd(turn, { toolId: 't1', toolName: 'read_file', status: 'done', summary: 'output a' });
  toolApp.handleToolStart(turn, { toolId: 't2', toolName: 'read_file', summary: 'b.txt' });
  toolApp.handleToolEnd(turn, { toolId: 't2', toolName: 'read_file', status: 'done', summary: 'output b' });
  toolApp.handleToolStart(turn, { toolId: 't3', toolName: 'bash', summary: 'npm test' });
  toolApp.handleToolEnd(turn, { toolId: 't3', toolName: 'bash', status: 'done' });
  toolApp.handleToolStart(turn, { toolId: 't4', toolName: 'read', summary: 'c.txt' });
  toolApp.handleToolEnd(turn, { toolId: 't4', toolName: 'read', status: 'failed', summary: 'boom' });

  const group = turn.flow.querySelector('.tool-group');
  assert.ok(group, 'live tool group is rendered');
  assert.equal(group.querySelector('.tool-group-label').textContent, 'Read 3 files · ran 1 command · 1 failed');
  assert.ok(group.classList.contains('is-done'));
  assert.equal(group.classList.contains('is-failed'), false);

  const body = group.querySelector('.tool-group-body');
  assert.equal(body.children.length, 3);

  const [first, second, third] = body.children;
  assert.equal(first.tagName, 'DETAILS');
  assert.ok(first.classList.contains('tool-run'));
  assert.equal(first.querySelector('.tool-run-label').textContent, 'Read ×2');
  assert.equal(first.querySelectorAll('svg.tool-run-icon').length, 1);
  assert.equal(first.querySelectorAll('svg.tool-run-chev').length, 1);
  assert.equal(first.querySelectorAll('.tool-pill').length, 2);
  assert.equal(turn.tools.get('t1').output.textContent, 'output a');
  assert.ok(turn.tools.get('t1').details.parentNode.classList.contains('tool-run-body'));

  assert.equal(second.querySelector('.tool-name').textContent, 'Ran');
  assert.equal(third.querySelector('.tool-name').textContent, 'Read');
  assert.ok(third.classList.contains('is-failed'));
  assert.equal(third.querySelector('.tool-status').textContent, 'failed');
});

test('renderPersistedToolGroup merges consecutive runs in order', () => {
  const group = toolApp.renderPersistedToolGroup([
    { content: 'read_file: a.txt' },
    { content: 'read_file: b.txt' },
    { content: 'bash: npm test' },
    { content: 'read: c.txt' },
  ]);

  assert.equal(
    group.querySelector('.tool-group-label').textContent,
    'Read 3 files · ran 1 command',
  );

  const body = group.querySelector('.tool-group-body');
  assert.ok(body, 'tool group body is rendered');
  assert.equal(body.children.length, 3);

  const [first, second, third] = body.children;
  assert.equal(first.tagName, 'DETAILS');
  assert.ok(first.classList.contains('tool-run'));
  assert.equal(first.querySelector('.tool-run-label').textContent, 'Read ×2');
  assert.equal(first.querySelectorAll('.tool-row-static').length, 2);
  assert.ok(first.querySelector('.tool-run-icon'), 'multi run head has an icon');
  assert.equal(first.querySelector('.tool-run-icon').getAttribute('width'), '16');

  assert.equal(second.querySelector('.tool-name').textContent, 'Ran');
  assert.equal(third.querySelector('.tool-name').textContent, 'Read');
  assert.ok(third.textContent.includes('c.txt'));
});

test('summarizeTools handles OpenCode file and Subagent-prefixed tool names', () => {
  assert.equal(
    summarizeTools([
      tool('file', 'web/style.css'),
      tool('file', 'web/index.html'),
      tool('Subagent · run_command', 'go test ./...'),
    ]),
    'Touched 2 files · ran 1 command',
  );
});

test('raw Codex tool names render verbs and buckets instead of falling into other tools', () => {
  assert.equal(summarizeTools([tool('commandExecution', 'npm test')]), 'Ran npm test');
  assert.equal(summarizeTools([tool('fileChange', 'a.txt')]), 'Edited a.txt');
  assert.equal(summarizeTools([tool('mcpToolCall', 'delegate_task')]), 'MCP call delegate_task');
  assert.equal(summarizeTools([tool('webSearch', 'docs')]), 'Searched web docs');
  assert.equal(
    summarizeTools([
      tool('commandExecution', 'one'),
      tool('bash', 'two'),
      tool('fileChange', 'a.txt'),
      tool('edit_file', 'b.txt'),
      tool('webSearch', 'one'),
      tool('web_search', 'two'),
    ]),
    'Edited 2 files · ran 2 commands · 2 web searches',
  );
});

test('renderPersistedToolGroup renders persisted Codex tool summaries with proper verbs', () => {
  const group = toolApp.renderPersistedToolGroup([
    { content: 'commandExecution: npm test' },
    { content: 'fileChange: a.txt' },
    { content: 'webSearch: docs' },
    { content: 'mcpToolCall: delegate_task' },
  ]);
  assert.equal(
    group.querySelector('.tool-group-label').textContent,
    'Edited 1 file · ran 1 command · 1 web search · +1 more',
  );
  const names = group.querySelectorAll('.tool-name').map((node) => node.textContent);
  assert.deepEqual(names, ['Ran', 'Edited', 'Searched web', 'MCP call']);
});

test('renderPersistedToolGroup keeps distinct unknown tools separate instead of merging into Other', () => {
  const { renderPersistedToolGroup } = toolApp;
  const group = renderPersistedToolGroup([
    { content: 'update_steps: step 1' },
    { content: 'update_steps: step 2' },
    { content: 'schedule: check timer' },
    { content: 'call_mcp_tool: delegate_task' },
    { content: 'call_mcp_tool: task_result' },
  ]);
  const body = group.children.find((c) => c.className === 'tool-group-body');
  assert.equal(body.children.length, 3);
  const labels = body.children.map((row) => {
    const head = row.children?.[0];
    if (head?.tagName === 'SUMMARY') {
      return head.children.find((c) => c.className === 'tool-run-label')?.textContent;
    }
    return row.children.find((c) => c.className === 'tool-name')?.textContent;
  });
  assert.deepEqual(labels, ['Updated plan ×2', 'Scheduled check', 'MCP call ×2']);
});

test('Claude Code tool names render verbs and buckets instead of falling into other tools', () => {
  assert.equal(summarizeTools([tool('Edit', 'a.go'), tool('Edit', 'b.go')]), 'Edited 2 files');
  assert.equal(
    summarizeTools([tool('Edit', 'a.go'), tool('MultiEdit', 'b.go'), tool('NotebookEdit', 'c.ipynb'), tool('Bash', 'go test')]),
    'Edited 3 files · ran 1 command',
  );
  assert.equal(summarizeTools([tool('WebFetch', 'https://example.com')]), 'Fetched https://example.com');
  assert.equal(summarizeTools([tool('TodoWrite', '')]), 'Updated plan');
});
