import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp } from './harness.mjs';

test('native slash commands exclude removed /diff command', () => {
  const app = loadApp();
  assert.equal(app.NATIVE_COMMANDS.has('diff'), false);
  assert.equal(app.NATIVE_COMMANDS.has('resolve'), true);
  assert.equal(app.NATIVE_COMMANDS.has('reopen'), true);
  assert.equal(app.NATIVE_COMMANDS.has('new'), true);
  assert.equal(app.NATIVE_COMMANDS.has('usage'), true);

  app.state.commands.set('', [
    { name: 'resolve', description: 'Mark current thread resolved', kind: 'native', source: 'ui' },
    { name: 'diff', description: 'Toggle git diff drawer', kind: 'native', source: 'ui' },
    { name: 'usage', description: 'Open usage and limits panel', kind: 'native', source: 'ui' },
    { name: 'plan', description: 'Plan step-by-step', kind: 'acp', source: 'acp' },
  ]);

  assert.deepEqual(app.filterCommands('').map(cmd => cmd.name), ['usage', 'plan']);
  app.state.currentThreadId = 'active';
  app.state.commands.get('').push({ name: 'reopen', kind: 'native' });
  const names = app.filterCommands('').map((cmd) => cmd.name);
  assert.deepEqual(names, ['resolve', 'usage', 'plan']);
  assert.deepEqual(app.filterCommands('diff'), []);
  app.state.currentThread = { id: 'active', resolved: true };
  assert.deepEqual(app.filterCommands('').map(cmd => cmd.name), ['usage', 'plan', 'reopen']);
});
