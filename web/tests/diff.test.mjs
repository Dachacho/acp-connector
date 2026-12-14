import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp, textOf } from './harness.mjs';

test('Git drawer shows totals and only renders patch text while expanded', () => {
  const { dom, document, renderDiff } = loadApp();
  dom.diffBody = document.createElement('div');
  dom.diffTotals = document.createElement('div');
  renderDiff({ files: [
    { path: 'file.js', added: 2, deleted: 1, patch: '@@ -1 +1,2 @@\n-old\n+<img>\n+new' },
    { path: 'new', untracked: true, added: 0, deleted: 0 },
  ] });
  assert.match(textOf(dom.diffTotals), /2 files.*\+2.*−1/);
  const row = dom.diffBody.children[0];
  assert.doesNotMatch(textOf(row), /<img>/);
  row.open = true;
  row.dispatch('toggle');
  assert.match(textOf(row), /\+<img>/);
  row.open = false;
  row.dispatch('toggle');
  assert.doesNotMatch(textOf(row), /<img>/);
  renderDiff({ files: [], truncated: true });
  assert.match(textOf(dom.diffBody), /incomplete/);
  renderDiff({ files: [] });
  assert.match(textOf(dom.diffBody), /clean/);
});

test('top bar ignores stale totals and hides clean or incomplete counts', async () => {
  const app = loadApp();
  const { dom, document, state, refreshDiffBadge } = app;
  dom.diffBadge = document.createElement('span');
  dom.diffBtn = document.createElement('button');
  const response = (added, deleted, truncated = false) => ({
    ok: true, headers: { get: () => 'application/json' },
    text: async () => JSON.stringify({ added, deleted, truncated }),
  });
  let finish;
  app.setFetch(() => new Promise(resolve => { finish = resolve; }));
  state.currentThreadId = 'old';
  const old = refreshDiffBadge(true);
  state.currentThreadId = 'new';
  app.setFetch(() => response(12, 3));
  await refreshDiffBadge(true);
  finish(response(99, 99));
  await old;
  assert.equal(textOf(dom.diffBadge), '+12−3');
  assert.equal(dom.diffBadge.hidden, false);
  for (const result of [response(0, 0), response(4, 2, true)]) {
    app.setFetch(() => result);
    await refreshDiffBadge();
    assert.equal(dom.diffBadge.hidden, true);
  }
});
