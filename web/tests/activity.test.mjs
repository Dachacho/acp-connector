import test from 'node:test';
import assert from 'node:assert/strict';

import { loadApp } from './harness.mjs';

const app = loadApp();

test('activitySummary folds a completed thought and tools into one line', () => {
  assert.equal(app.activitySummary({ thought: true, tools: 4 }), 'Thought · 4 tools');
  assert.equal(app.activitySummary({ thought: true, tools: 1 }), 'Thought · 1 tool');
});

test('activitySummary keeps tools-only and failure counts honest', () => {
  assert.equal(app.activitySummary({ tools: 2 }), '2 tools');
  assert.equal(app.activitySummary({ thought: true, tools: 0 }), 'Thought');
  assert.equal(app.activitySummary({ tools: 3, failed: 1 }), '3 tools · 1 failed');
  assert.equal(app.activitySummary(), 'Activity');
});

test('foldActivity wraps completed work in one closed details line', () => {
  const flow = app.el('div', 'flow');
  const thought = app.el('details', 'thought');
  const tools = app.el('details', 'tool-group');
  flow.append(thought, tools);

  const group = app.foldActivity({ flow }, thought, [tools], { thought: true, tools: 2 });

  assert.equal(group.tagName, 'DETAILS');
  assert.equal(group.className, 'activity-group');
  assert.notEqual(group.open, true);
  assert.equal(group.querySelector('.activity-label').textContent, 'Thought · 2 tools');
  assert.equal(group.querySelector('.activity-body').children.length, 2);
  assert.equal(flow.children.length, 1);
  assert.equal(thought.open, true);
  assert.equal(tools.open, true);
});

test('live thought and tool groups start collapsed', () => {
  const turn = app.createAssistantTurn({ provider: 'opencode', model: 'deepseek' });

  app.appendTurnThought(turn, 'thinking about it');
  assert.equal(turn.thought.hidden, false);
  assert.notEqual(turn.thought.open, true);

  app.handleToolStart(turn, { toolId: 't1', toolName: 'read', summary: 'a.txt' });
  const group = turn.flow.querySelector('.tool-group');
  assert.ok(group, 'tool group is rendered');
  assert.notEqual(group.open, true);
});

test('finishing preserves tool groups on either side of assistant text', () => {
  const turn = app.createAssistantTurn({ provider: 'opencode' });
  app.handleToolStart(turn, { toolId: 'first', toolName: 'read' });
  app.appendTurnText(turn, 'Checking the file.');
  app.handleToolStart(turn, { toolId: 'second', toolName: 'write' });
  app.appendTurnText(turn, 'Finished.');
  const before = [...turn.flow.children];
  assert.equal(before.length, 4);
  app.finishTurn(turn);
  assert.deepEqual([...turn.flow.children], before);
});

test('a lone tool group keeps its descriptive summary instead of an activity line', () => {
  const turn = app.createAssistantTurn({ provider: 'opencode' });
  app.handleToolStart(turn, { toolId: 't1', toolName: 'read', summary: 'a.txt' });
  app.handleToolEnd(turn, { toolId: 't1', toolName: 'read', status: 'completed', summary: 'done' });

  app.finishTurn(turn);

  const [group] = turn.flow.children;
  assert.equal(group.className, 'tool-group is-done');
  assert.equal(turn.flow.querySelector('.activity-group'), null);
  assert.equal(group.querySelector('.tool-group-label').textContent, 'Read a.txt');
});

test('a thought directly above a closed tool group folds without reordering', () => {
  const turn = app.createAssistantTurn({ provider: 'opencode' });
  app.appendTurnThought(turn, 'thinking it over');
  app.handleToolStart(turn, { toolId: 't1', toolName: 'read', summary: 'a.txt' });
  app.handleToolEnd(turn, { toolId: 't1', toolName: 'read', status: 'completed', summary: 'done' });
  app.appendTurnText(turn, 'All done.');

  app.finishTurn(turn);

  const kids = [...turn.flow.children];
  assert.equal(kids.length, 2);
  assert.equal(kids[0].className, 'activity-group');
  assert.equal(kids[0].querySelector('.activity-label').textContent, 'Thought · 1 tool');
  assert.equal(kids[1].className, 'md');
  assert.deepEqual(
    [...kids[0].querySelector('.activity-body').children].map((node) => node.className),
    ['thought', 'tool-group is-done'],
  );
});

test('intervening assistant text keeps a thought and later tools unfolded', () => {
  const turn = app.createAssistantTurn({ provider: 'opencode' });
  app.appendTurnThought(turn, 'thinking');
  app.appendTurnText(turn, 'Checking the file.');
  app.handleToolStart(turn, { toolId: 't1', toolName: 'read', summary: 'a.txt' });
  const before = [...turn.flow.children];

  app.finishTurn(turn);

  assert.deepEqual([...turn.flow.children], before);
  assert.equal(turn.flow.querySelector('.activity-group'), null);
});
