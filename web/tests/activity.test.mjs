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
