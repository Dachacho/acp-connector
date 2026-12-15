import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp } from './harness.mjs';

test('mentions prioritize pins, then recent groups and submit only whole tokens', () => {
  const app = loadApp();
  const { state } = app;
  state.models = ['one', 'two', 'three'].map(id => ({ provider: 'acp', id, label: 'Alpha ' + id }));
  state.pinnedModels = ['acp::two'];
  state.recentModels = ['acp::three'];
  assert.deepEqual(Array.from(app.mentionGroups('alp'), group => group.baseId), ['two', 'three', 'one']);
  assert.equal(app.mentionGroups('alp-thr').length, 1);
  state.currentThreadId = 'a';
  const ref = { token: '@two', provider: 'acp', model: 'two', label: 'Alpha two' };
  app.storeMentions([ref, { ...ref, token: '@one' }]);
  assert.equal(JSON.stringify(app.submittedMentions('ask @two, @one-more x@one')), JSON.stringify([ref]));
  state.currentThreadId = 'b';
  assert.equal(app.submittedMentions('@two').length, 0);
});

test('preference boot migrates local pins once and adopts the saved worker', async () => {
  const app = loadApp();
  app.state.pinnedModels = ['acp::alpha'];
  const patches = [];
  app.setFetch(async (path, init) => {
    assert.equal(path, '/api/prefs');
    if (init.method === 'PATCH') patches.push(JSON.parse(init.body));
    return Response.json({ pinnedModels: [], defaultDelegateProvider: 'acp', defaultDelegateModel: 'alpha-medium' });
  });
  await app.loadPrefs();
  assert.deepEqual(patches, [{ pinnedModels: ['acp::alpha'] }]);
  assert.equal(app.state.defaultDelegateModel, 'alpha-medium');
  assert.equal(app.localStorage.getItem('acp-connector.pinnedModels'), '[]');
});

test('Shift+Tab cycles the effective default effort and wraps', () => {
  const app = loadApp();
  app.dom.threadTitle = app.document.createElement('h1');
  app.state.drafting = true;
  app.state.models = app.normalizeModels({ models: [{ provider: 'codex', id: 'astra', defaultEffort: 'medium', reasoningEfforts: ['low', 'medium', 'high'] }] });
  app.state.selection = { provider: 'codex', model: 'astra' };
  let prevented = false;
  app.handlePromptKey({ key: 'Tab', shiftKey: true, preventDefault() { prevented = true; } });
  assert.ok(prevented);
  assert.equal(app.state.selection.model, 'astra#effort=high');
  app.cycleEffort();
  assert.equal(app.state.selection.model, 'astra#effort=low');
});

test('exact mention outranks pinned prefix and fuzzy matches', () => {
  const app = loadApp();
  app.state.models = ['alphabet', 'alpha', 'alxxpha'].map(id => ({ provider: 'acp', id, label: id }));
  app.state.pinnedModels = ['acp::alxxpha', 'acp::alphabet'];
  assert.deepEqual(Array.from(app.mentionGroups('alpha'), group => group.baseId), ['alpha', 'alphabet', 'alxxpha']);
});
