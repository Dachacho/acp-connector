/* F21 regression: tool-name lookups must use own properties only. Plain-object
   lookups let names like "constructor" or "__proto__" hit Object.prototype,
   which made toolRunLabel call charAt() on a function and broke rendering. */
import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp, textOf } from './harness.mjs';

const app = loadApp();
const { formatToolLabel, summarizeTools, renderPersistedToolGroup } = app;

const PROTO_NAMES = ['constructor', '__proto__', 'toString', 'hasOwnProperty', 'valueOf', '__defineGetter__'];

test('F21: formatToolLabel always returns a string for prototype-chain names', () => {
  for (const name of PROTO_NAMES) {
    const label = formatToolLabel(name);
    assert.equal(typeof label, 'string', `formatToolLabel(${name}) must be a string`);
  }
});

test('F21: formatToolLabel returns the raw name for prototype-chain keys', () => {
  assert.equal(formatToolLabel('constructor'), 'constructor');
  assert.equal(formatToolLabel('toString'), 'toString');
  assert.equal(formatToolLabel('hasOwnProperty'), 'hasOwnProperty');
});

test('F21: formatToolLabel still maps real tool verbs', () => {
  assert.equal(formatToolLabel('read_file'), 'Read');
  assert.equal(formatToolLabel('Bash'), 'Ran');
  assert.equal(formatToolLabel('WebFetch'), 'Fetched');
});

test('F21: summarizeTools does not throw on prototype-chain tool names', () => {
  const single = summarizeTools([{ name: 'constructor', detail: '' }]);
  assert.equal(typeof single, 'string');
  const multi = summarizeTools([
    { name: 'constructor', detail: '' },
    { name: '__proto__', detail: '' },
    { name: 'toString', detail: '' },
  ]);
  assert.equal(typeof multi, 'string');
});

test('F21: rendering persisted tool groups with constructor / __proto__ does not throw', () => {
  const items = [
    { name: 'constructor', detail: 'x' },
    { name: '__proto__', detail: 'y' },
    'toString: z',
    { name: 'constructor', detail: 'again' },
    { name: 'constructor', detail: 'and again' },
  ];
  let node;
  assert.doesNotThrow(() => { node = renderPersistedToolGroup(items); });
  assert.ok(node, 'expected a tool group element');
  const text = textOf(node);
  assert.match(text, /constructor/);
  assert.match(text, /toString/);
});

test('F21: a single persisted constructor tool renders as a row', () => {
  let node;
  assert.doesNotThrow(() => { node = renderPersistedToolGroup([{ name: 'constructor', detail: '' }]); });
  assert.match(textOf(node), /constructor/);
});
