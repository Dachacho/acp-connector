import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp } from './harness.mjs';

test('pre-rename acp-connector.* keys move to ramen.* once, new values win', () => {
  const app = loadApp();
  const ls = app.localStorage;
  ls.setItem('acp-connector.token', 'tok-old');
  ls.setItem('acp-connector.draft.thr_1', 'half a prompt');
  ls.setItem('acp-connector.pinnedModels', '["claude/opus"]');
  ls.setItem('acp-connector.replyFont', 'mono');
  ls.setItem('ramen.notifications', '0');
  ls.setItem('acp-connector.notifications', '');
  ls.setItem('unrelated.key', 'keep');

  assert.equal(app.migrateLegacyStorage(ls), 5);
  assert.equal(ls.getItem('ramen.token'), 'tok-old');
  assert.equal(ls.getItem('ramen.draft.thr_1'), 'half a prompt');
  assert.equal(ls.getItem('ramen.pinnedModels'), '["claude/opus"]');
  assert.equal(ls.getItem('ramen.replyFont'), 'mono');
  // A value already stored under the new name is not overwritten.
  assert.equal(ls.getItem('ramen.notifications'), '0');
  assert.equal(ls.getItem('unrelated.key'), 'keep');
  for (let i = 0; i < ls.length; i += 1) assert.ok(!ls.key(i).startsWith('acp-connector.'));

  // Running again is a no-op.
  assert.equal(app.migrateLegacyStorage(ls), 0);
  assert.equal(ls.getItem('ramen.token'), 'tok-old');
});

test('migration tolerates storage without key enumeration', () => {
  const app = loadApp();
  assert.equal(app.migrateLegacyStorage({ getItem: () => null }), 0);
  assert.equal(app.migrateLegacyStorage(null), 0);
});
