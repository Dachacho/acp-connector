import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp, textOf } from './harness.mjs';

const app = loadApp();

/* Collect the set of class names on element nodes of a rendered fragment. */
function spanClasses(frag) {
  const out = new Set();
  for (const node of frag.childNodes) {
    if (node.tagName && node.className) out.add(node.className);
  }
  return out;
}

test('highlightCode is linear on unclosed block comments', () => {
  const input = '/* '.repeat(100000); /* ~300 KB, no closing */
  const start = process.hrtime.bigint();
  const frag = app.highlightCode(input, 'js');
  const elapsedMs = Number(process.hrtime.bigint() - start) / 1e6;

  assert.equal(textOf(frag), input, 'no text dropped on unclosed comment');
  assert.ok(elapsedMs < 1200, `took ${elapsedMs.toFixed(1)}ms, expected < 1200ms`);
});

test('normal JS produces tok-com/tok-str/tok-kw/tok-num spans', () => {
  const code = 'const x = 42; // line\n/* block */ const s = "str"; let b = true;';
  const frag = app.highlightCode(code, 'js');
  const classes = spanClasses(frag);

  assert.ok(classes.has('tok-com'), 'has tok-com');
  assert.ok(classes.has('tok-str'), 'has tok-str');
  assert.ok(classes.has('tok-kw'), 'has tok-kw');
  assert.ok(classes.has('tok-num'), 'has tok-num');
  assert.equal(textOf(frag), code, 'text preserved');
});

test('multi-line template literal stays one string token', () => {
  const code = 'const s = `line one\nline two`;';
  const frag = app.highlightCode(code, 'js');
  const stringTok = frag.childNodes.find((node) => node.className === 'tok-str');
  assert.ok(stringTok, 'has tok-str');
  assert.equal(stringTok.textContent, '`line one\nline two`');
  assert.equal(textOf(frag), code, 'text preserved');
});

test('renderCodeViewer highlight guard rejects large files and long lines', () => {
  assert.equal(app.shouldHighlightLine(50000, 2000), true);
  assert.equal(app.shouldHighlightLine(50001, 10), false);
  assert.equal(app.shouldHighlightLine(10, 2001), false);
});

test('unterminated string does not drop text', () => {
  const code = 'const s = "abc';
  const frag = app.highlightCode(code, 'js');
  assert.equal(textOf(frag), code);
});

test('hash-comment languages use # comments and strings', () => {
  const code = 'x = 1  # comment\ns = "hi"\nname = \'bob\'';
  const frag = app.highlightCode(code, 'py');
  const classes = spanClasses(frag);

  assert.ok(classes.has('tok-com'), 'has tok-com');
  assert.ok(classes.has('tok-str'), 'has tok-str');
  assert.equal(textOf(frag), code, 'text preserved');
});

test('diff/patch lines use tok-hunk/tok-add/tok-del', () => {
  const code = '@@ -1 +1 @@\n+added\n-deleted\n context';
  const frag = app.highlightCode(code, 'diff');
  const classes = spanClasses(frag);

  assert.ok(classes.has('tok-hunk'), 'has tok-hunk');
  assert.ok(classes.has('tok-add'), 'has tok-add');
  assert.ok(classes.has('tok-del'), 'has tok-del');
  assert.equal(textOf(frag), code, 'text preserved');
});

function setupCodeViewer() {
  const instance = loadApp();
  const mk = (tag) => instance.document.createElement(tag);
  const dom = instance.dom;
  dom.codeDrawer = mk('section');
  dom.codeDrawer.hidden = false;
  dom.drawerBackdrop = mk('div');
  dom.drawerBackdrop.hidden = true;
  dom.codeBody = mk('div');
  dom.codeTabs = mk('div');
  dom.codeFileName = mk('span');
  dom.codeFilePath = mk('div');
  dom.copyCodeBtn = mk('button');
  dom.wrapCodeBtn = mk('button');
  dom.usageDrawer = mk('section');
  dom.usageDrawer.hidden = true;
  dom.toasts = mk('div');
  instance.codeViewer.tabs = [];
  instance.codeViewer.activePath = '';
  instance.codeViewer.loadSeq = 0;
  return instance;
}

function makeTab(path, overrides = {}) {
  const name = path.split('/').pop();
  return {
    path, name, lang: 'txt', line: 0, endLine: 0, content: '', truncated: false,
    binary: false, isDir: false, entries: [], size: 0, ...overrides,
  };
}

function jsonResponse(payload, status = 200, statusText = 'OK') {
  return {
    status,
    ok: status >= 200 && status < 300,
    statusText,
    headers: { get: (name) => (name.toLowerCase() === 'content-type' ? 'application/json' : '') },
    text: async () => JSON.stringify(payload),
  };
}

const settle = () => new Promise((resolve) => setImmediate(resolve));

test('failed refetch of unloaded tab restores previous loaded tab', async () => {
  const instance = setupCodeViewer();
  const good = makeTab('/good.txt', { content: 'good content', unloaded: false });
  const gone = makeTab('/gone.txt', { unloaded: true });
  instance.codeViewer.tabs = [good, gone];
  instance.codeViewer.activePath = '/good.txt';
  instance.setFetch(async () => jsonResponse({ error: 'file deleted' }, 404, 'Not Found'));

  instance.activateCodeTab(gone);
  await settle();

  assert.equal(instance.codeViewer.activePath, '/good.txt');
  assert.equal(instance.activeCodeTab().path, '/good.txt');
  assert.equal(instance.activeCodeTab().unloaded, false);
  assert.ok(instance.dom.codeBody.textContent.includes('good content'));
});

test('closing active tab to a failing unloaded tab shows error instead of blank', async () => {
  const instance = setupCodeViewer();
  const good = makeTab('/good.txt', { content: 'good content', unloaded: false });
  const gone = makeTab('/gone.txt', { unloaded: true });
  instance.codeViewer.tabs = [good, gone];
  instance.codeViewer.activePath = '/good.txt';
  instance.setFetch(async () => jsonResponse({ error: 'file deleted' }, 404, 'Not Found'));

  instance.closeCodeTab('/good.txt');
  await settle();

  assert.equal(instance.codeViewer.activePath, '');
  assert.equal(instance.codeViewer.tabs.length, 1);
  assert.ok(instance.dom.codeBody.textContent.includes('file deleted'));
});

test('closing code viewer while a file load is in flight ignores stale response', async () => {
  const instance = setupCodeViewer();
  let resolveFetch;
  const responsePromise = new Promise((resolve) => { resolveFetch = resolve; });
  instance.setFetch(() => responsePromise);

  const pending = instance.openCodeTarget('/slow.txt');
  instance.closeCodeViewer();
  const seqAfterClose = instance.codeViewer.loadSeq;
  resolveFetch(jsonResponse({ path: '/slow.txt', name: 'slow.txt', lang: 'txt', content: 'stale content' }));
  await pending;

  assert.equal(instance.codeViewer.loadSeq, seqAfterClose);
  assert.equal(instance.codeViewer.tabs.length, 0);
  assert.equal(instance.codeViewer.activePath, '');
  assert.ok(!instance.dom.codeBody.textContent.includes('stale content'));
});
