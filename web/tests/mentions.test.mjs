import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp, textOf } from './harness.mjs';

function setupMentionDom(app, value = '') {
  const { document } = app;
  for (const key of Object.keys(app.dom)) delete app.dom[key];
  const prompt = document.createElement('textarea');
  prompt.value = value;
  prompt.selectionStart = value.length;
  prompt.selectionEnd = value.length;
  const pop = document.createElement('div');
  pop.hidden = true;
  const list = document.createElement('div');
  list.className = 'mention-list';
  const foot = document.createElement('div');
  foot.className = 'mention-foot';
  foot.hidden = true;
  pop.appendChild(list);
  pop.appendChild(foot);
  app.dom.prompt = prompt;
  app.dom.mentionPop = pop;
  app.dom.mentionList = list;
  app.dom.mentionFoot = foot;
  app.state.drafting = true;
  app.state.draft = { cwd: '/tmp/project', mentions: [] };
  app.state.currentThreadId = null;
  return app.dom;
}

const opusModels = () => [
  { provider: 'claude', id: 'opus', label: 'Opus', reasoningEfforts: ['low', 'medium', 'high'], defaultEffort: 'medium' },
  { provider: 'codex', id: 'gpt-5.3-astra', label: 'GPT-5.3-Astra', reasoningEfforts: ['low', 'high', 'xhigh'], defaultEffort: 'high' },
  { provider: 'opencode', id: 'deepseek', label: 'DeepSeek' },
  { provider: 'acp', id: 'gemini-4-neon-high', label: 'Gemini 4 Neon (High)' },
];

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

test('effort suffixes in @query filter models, preselect the pill, and update the footer hint', () => {
  const app = loadApp();
  app.state.models = app.normalizeModels({ models: opusModels() });

  const parsed = app.parseMentionQuery('opus-med');
  assert.equal(parsed.raw, 'opus-med');
  assert.equal(parsed.base, 'opus');
  assert.equal(parsed.effort, 'medium');
  assert.equal(app.parseMentionQuery('gpt-xhigh').effort, 'xhigh');
  assert.deepEqual(Array.from(app.mentionGroups('opus-med'), group => group.name), ['Opus']);
  assert.deepEqual(Array.from(app.mentionGroups('gpt-xhigh'), group => group.name), ['GPT-5.3-Astra']);
  assert.deepEqual(Array.from(app.mentionGroups('opus-xhigh'), group => group.name), []);

  const dom = setupMentionDom(app, '@opus-med');
  app.updateMentions();
  assert.equal(dom.mentionPop.hidden, false);
  const rows = dom.mentionList.querySelectorAll('.model-row');
  assert.equal(rows.length, 1);
  assert.equal(rows[0].querySelector('.model-row-name').textContent, 'Opus');
  assert.equal(rows[0].querySelector('.effort-pill.is-on').dataset.effort, 'medium');
  assert.equal(dom.mentionFoot.hidden, false);
  assert.match(textOf(dom.mentionFoot), /←.*→.*effort/);

  // Single-effort models still show the footer without the effort shortcut.
  dom.prompt.value = '@gemini-high';
  dom.prompt.selectionStart = dom.prompt.value.length;
  app.updateMentions();
  assert.match(textOf(dom.mentionFoot), /insert/);
  assert.doesNotMatch(textOf(dom.mentionFoot), /effort/);

  // Keyboard cycling starts from the query-preselected effort.
  dom.prompt.value = '@gpt-xhigh';
  dom.prompt.selectionStart = dom.prompt.value.length;
  app.updateMentions();
  assert.equal(dom.mentionList.querySelector('.effort-pill.is-on').dataset.effort, 'xhigh');
  const event = { key: 'ArrowLeft', preventDefault() {}, stopPropagation() {} };
  assert.equal(app.handleMentionKey(event), true);
  assert.equal(dom.mentionList.querySelector('.effort-pill.is-on').dataset.effort, 'high');
});

test('mention search matches provider aliases, highlights hits, and marks pinned/recent rows', () => {
  const app = loadApp();
  app.state.models = opusModels();
  app.state.pinnedModels = ['codex::gpt-5.3-astra'];
  app.state.recentModels = ['opencode::deepseek'];

  assert.deepEqual(Array.from(app.mentionGroups('claude'), group => group.provider), ['claude']);
  assert.deepEqual(Array.from(app.mentionGroups('codex'), group => group.provider), ['codex']);
  assert.deepEqual(Array.from(app.mentionGroups('opencode'), group => group.provider), ['opencode']);
  assert.ok(Array.from(app.mentionGroups('acp'), group => group.provider).includes('acp'));
  assert.ok(Array.from(app.mentionGroups('gemini'), group => group.provider).includes('acp'));
  assert.equal(app.mentionGroups('')[0].key, 'codex::gpt-5.3-astra');

  const dom = setupMentionDom(app, 'ask (@op');
  app.updateMentions();
  let row = dom.mentionList.querySelector('.model-row');
  assert.equal(row.querySelector('.model-row-name').querySelector('.mention-hit').textContent, 'Op');

  dom.prompt.value = '@claude';
  dom.prompt.selectionStart = dom.prompt.value.length;
  app.updateMentions();
  row = dom.mentionList.querySelector('.model-row');
  assert.equal(row.querySelector('.mention-provider').querySelector('.mention-hit').textContent, 'Claude');

  dom.prompt.value = '@acp';
  dom.prompt.selectionStart = dom.prompt.value.length;
  app.updateMentions();
  row = dom.mentionList.querySelector('.model-row');
  assert.equal(row.querySelector('.mention-provider').querySelector('.mention-hit').textContent, 'ACP');

  const pinnedGroup = app.mentionGroups('codex')[0];
  const recentGroup = app.mentionGroups('opencode')[0];
  assert.equal(app.modelRow(pinnedGroup, 0, () => {}, null, '').querySelector('.mention-cue').textContent, 'Pinned');
  assert.equal(app.modelRow(recentGroup, 1, () => {}, null, '').querySelector('.mention-cue').textContent, 'Recent');
});

test('mention triggers after punctuation, ignores emails, suppresses re-open on tokens, and preserves punctuated refs', () => {
  const app = loadApp();
  app.state.models = app.normalizeModels({ models: opusModels() });
  const dom = setupMentionDom(app, 'and (@opu');
  app.updateMentions();
  assert.equal(dom.mentionPop.hidden, false);
  assert.equal(dom.mentionList.querySelectorAll('.model-row').length, 1);

  for (const text of ['user@example.com', 'mail foo.bar@example.com', 'café@example.com']) {
    dom.prompt.value = text;
    dom.prompt.selectionStart = text.length;
    app.updateMentions();
    assert.equal(dom.mentionPop.hidden, true, text);
  }

  for (const text of ['see [@opu', 'start\n@opu', '(@opu']) {
    dom.prompt.value = text;
    dom.prompt.selectionStart = text.length;
    app.updateMentions();
    assert.equal(dom.mentionPop.hidden, false, text);
  }

  app.state.draft.mentions = [{ token: '@opus-high', provider: 'claude', model: 'opus#effort=high', label: 'Opus' }];
  assert.equal(app.submittedMentions('fix (see @opus-high), now').length, 1);
  assert.equal(app.submittedMentions('fix (see @opus-high), now')[0].token, '@opus-high');
  assert.equal(app.submittedMentions('mail user@opus-high.com').length, 0);
  assert.equal(app.submittedMentions('ask @opus-highway').length, 0);

  dom.prompt.value = '@opus-high ';
  dom.prompt.selectionStart = dom.prompt.value.length;
  app.updateMentions();
  assert.equal(dom.mentionPop.hidden, true);
  dom.prompt.value = '@opus-high';
  dom.prompt.selectionStart = dom.prompt.value.length;
  app.updateMentions();
  assert.equal(dom.mentionPop.hidden, true);

  // Insert inside parentheses: no stray space before the closing paren.
  dom.prompt.value = 'fix (@opu)';
  dom.prompt.selectionStart = dom.prompt.value.length - 1;
  app.updateMentions();
  const event = { key: 'Enter', preventDefault() {}, stopPropagation() {} };
  assert.equal(app.handleMentionKey(event), true);
  assert.equal(dom.prompt.value, 'fix (@opus-medium)');
  assert.equal(app.submittedMentions(dom.prompt.value)[0].token, '@opus-medium');

  // Backspace over an inserted token's trailing space does not re-open the picker.
  dom.prompt.value = '@opus-high';
  dom.prompt.selectionStart = dom.prompt.value.length;
  app.updateMentions();
  assert.equal(dom.mentionPop.hidden, false);
  const insertEvent = { key: 'Enter', preventDefault() {}, stopPropagation() {} };
  assert.equal(app.handleMentionKey(insertEvent), true);
  assert.equal(dom.prompt.value, '@opus-high ');
  dom.prompt.value = '@opus-high';
  dom.prompt.selectionStart = dom.prompt.value.length;
  app.updateMentions();
  assert.equal(dom.mentionPop.hidden, true);

  // Editing inside an existing token also stays quiet until the token is changed.
  dom.prompt.value = '@opus-high';
  dom.prompt.selectionStart = 4;
  app.updateMentions();
  assert.equal(dom.mentionPop.hidden, true);
});
