import { test } from 'node:test';
import assert from 'node:assert/strict';
import { loadApp, textOf } from './harness.mjs';

const app = loadApp();

test('blockquote: no stack overflow on deeply nested quote markers', () => {
  const node = app.renderMarkdown('> '.repeat(10000) + 'hi');
  assert.match(textOf(node), /hi/);
});

test('nested list: no stack overflow on deeply increasing indentation', () => {
  const lines = [];
  /* One space per level is still >6k nested calls (the old stack ceiling),
     without building a needlessly huge fixture. */
  for (let i = 0; i < 8500; i++) lines.push(' '.repeat(i) + '- item' + i);
  const node = app.renderMarkdown(lines.join('\n'));
  const text = textOf(node);
  assert.match(text, /item0/);
  assert.match(text, /item8499/);
});

test('fenced code block accepts an arbitrary info string', () => {
  const node = app.renderMarkdown('```ts title="app.ts"\nconst x = 1;\n```');
  assert.equal(node.querySelector('.code-lang').textContent, 'ts');
  assert.match(textOf(node), /const x = 1/);
});

test('fenced code block strips brace class info strings', () => {
  const node = app.renderMarkdown('```{.python}\nprint(1)\n```');
  assert.equal(node.querySelector('.code-lang').textContent, 'python');
});

test('triple asterisk renders bold italic cleanly', () => {
  assert.equal(textOf(app.renderMarkdown('***bold italic***')), 'bold italic');
});

test('underscore emphasis keeps snake_case intact', () => {
  assert.equal(textOf(app.renderMarkdown('_snake_case_')), 'snake_case');
});

test('backticks inside bold do not confuse the closing delimiter', () => {
  assert.equal(textOf(app.renderMarkdown('**use `code` here**')), 'use code here');
  assert.equal(textOf(app.renderMarkdown('**a `**` b**')), 'a ** b');
});

test('markdown links balance parentheses in the destination', () => {
  const node = app.renderMarkdown('[Foo](https://en.wikipedia.org/wiki/Foo_(bar))');
  const link = node.querySelector('a');
  assert.ok(link);
  assert.equal(link.href, 'https://en.wikipedia.org/wiki/Foo_(bar)');
  assert.equal(link.textContent, 'Foo');
});

test('splitTableRow does not split on a pipe inside backticks', () => {
  assert.deepEqual([...app.splitTableRow('| `x|y` | z |')], ['`x|y`', 'z']);
  assert.deepEqual([...app.splitTableRow('| a | b\\|c |')], ['a', 'b|c']);
});

test('table render keeps a backtick pipe inside one cell', () => {
  const node = app.renderMarkdown('| a | b |\n| --- | --- |\n| `x|y` | z |');
  assert.match(textOf(node), /x\|y/);
});

test('unmatched backtick runs stay literal without pairing across text', () => {
  assert.equal(textOf(app.renderMarkdown('``foo`bar')), '``foo`bar');
  assert.equal(app.renderMarkdown('``foo`bar').querySelector('code'), null);
});

test('pathological inline delimiters stay bounded', () => {
  const start = process.hrtime.bigint();
  app.renderMarkdown('[a]('.repeat(20000));
  app.renderMarkdown('['.repeat(50000));
  app.renderMarkdown('`'.repeat(20000));
  app.splitTableRow('`'.repeat(20000));
  const elapsedMs = Number(process.hrtime.bigint() - start) / 1e6;
  assert.ok(elapsedMs < 1500, `took ${elapsedMs.toFixed(1)}ms, expected < 1500ms`);
});

test('code wrap toggles per block without changing the source', () => {
  const source = 'first\nsecond\n';
  const block = app.codeBlock(source, 'text');
  const toggle = block.querySelector('.code-wrap');
  assert.equal(block.querySelector('pre').dataset.lines, '1\n2');
  assert.equal(toggle.getAttribute('aria-pressed'), 'false');
  toggle.dispatch('click');
  assert.ok(block.classList.contains('is-wrapped'));
  assert.equal(toggle.getAttribute('aria-pressed'), 'true');
  assert.equal(textOf(block.querySelector('code')), source);
  toggle.dispatch('click');
  assert.equal(block.classList.contains('is-wrapped'), false);
  assert.equal(app.codeBlock('line\n'.repeat(501), 'text').querySelector('pre').dataset.lines, undefined);
});
