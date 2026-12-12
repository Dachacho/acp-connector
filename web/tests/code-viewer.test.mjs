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
