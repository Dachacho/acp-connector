/* F20 regression: user-controlled markdown/choice text must not trigger
   super-linear regex backtracking (ReDoS). Each render must stay well under
   the budget; the pre-fix regexes took seconds on these inputs. */
import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp, textOf } from './harness.mjs';

const app = loadApp();

const BUDGET_MS = 50;

function timed(fn) {
  const start = performance.now();
  const result = fn();
  return { result, elapsed: performance.now() - start };
}

test('F20: heading with thousands of inner spaces renders in linear time', () => {
  const input = '# a' + ' '.repeat(4000) + 'b';
  const { result, elapsed } = timed(() => app.renderMarkdown(input));
  assert.ok(elapsed < BUDGET_MS, `took ${elapsed.toFixed(1)}ms`);
  const heading = result.querySelector('h1');
  assert.ok(heading, 'expected an h1 element');
  assert.match(textOf(heading), /a\s+b/);
});

test('F20: heading with trailing spaces and hashes keeps the closing-sequence semantics', () => {
  assert.equal(textOf(app.renderMarkdown('# Title ##')).trim(), 'Title');
  assert.equal(textOf(app.renderMarkdown('## Closing #   ')).trim(), 'Closing');
  assert.equal(textOf(app.renderMarkdown('# #')).trim(), '');
  /* A hash glued to a word is content, not a closing sequence (unchanged). */
  assert.equal(textOf(app.renderMarkdown('# foo#')).trim(), 'foo');
});

test('F20: long non-matching heading tail stays linear', () => {
  const input = '# ' + 'x '.repeat(3000) + '#'.repeat(3000) + ' '.repeat(3000) + '!';
  const { elapsed } = timed(() => app.renderMarkdown(input));
  assert.ok(elapsed < BUDGET_MS, `took ${elapsed.toFixed(1)}ms`);
});

test('F20: long table separator line that is not a separator is rejected quickly', () => {
  const sep = '|' + ' '.repeat(5000) + '---' + ' '.repeat(5000) + 'x';
  const input = `| a | b |\n${sep}\n| 1 | 2 |`;
  const { result, elapsed } = timed(() => app.renderMarkdown(input));
  assert.ok(elapsed < BUDGET_MS, `took ${elapsed.toFixed(1)}ms`);
  assert.equal(result.querySelector('table'), null);
});

test('F20: long valid table separator still renders a table in linear time', () => {
  const cols = 1500;
  const header = `| ${Array.from({ length: cols }, (_, i) => `h${i}`).join(' | ')} |`;
  const sep = `| ${Array.from({ length: cols }, () => '---').join(' | ')} |`;
  const input = `${header}\n${sep}\n| ${Array.from({ length: cols }, () => '1').join(' | ')} |`;
  const { result, elapsed } = timed(() => app.renderMarkdown(input));
  assert.ok(elapsed < 500, `took ${elapsed.toFixed(1)}ms`);
  assert.ok(result.querySelector('table'), 'expected a table element');
});

test('F20: table separator with huge whitespace runs between cells is linear', () => {
  const pad = ' '.repeat(4000);
  const sep = `|${pad}---${pad}|${pad}---${pad}|${pad}x`;
  const input = `| a | b |\n${sep}`;
  const { elapsed } = timed(() => app.renderMarkdown(input));
  assert.ok(elapsed < BUDGET_MS, `took ${elapsed.toFixed(1)}ms`);
});

test('F20: numbered choice line with a long whitespace tail is linear', () => {
  const line = `1. first option${' '.repeat(5000)}x`;
  const text = `Which one would you like?\n${line}\n2. second\n`;
  const { result, elapsed } = timed(() => app.extractChoiceOptions(text));
  assert.ok(elapsed < BUDGET_MS, `took ${elapsed.toFixed(1)}ms`);
  assert.equal(result[0].label, 'first option x');
});

test('F20: choice label with many unmatched link openers is linear', () => {
  const text = `Which one?\n1. ${'['.repeat(20000)}\n2. ${'[a]('.repeat(5000)}\n`;
  const { elapsed } = timed(() => app.extractChoiceOptions(text));
  assert.ok(elapsed < BUDGET_MS, `took ${elapsed.toFixed(1)}ms`);
});
