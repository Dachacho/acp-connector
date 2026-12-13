/* Static import audit: the runtime harness concatenates modules into one
   scope, so a missing `import { foo }` still passes there but throws in the
   browser ("foo is not defined"). This test parses the real module graph and
   flags cross-module references that were never imported. */

import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync, readdirSync } from 'node:fs';

import { MODULE_ORDER as MODULES } from './harness.mjs';

test('test harness covers all embedded UI modules', () => {
  const files = readdirSync(new URL('../js/', import.meta.url)).filter(file => file.endsWith('.js'));
  assert.deepEqual(MODULES.map(name => name + '.js').sort(), files.sort());
});

const source = Object.fromEntries(MODULES.map((name) => [
  name,
  readFileSync(new URL(`../js/${name}.js`, import.meta.url), 'utf8'),
]));

test('named imports resolve to exports in the referenced module', () => {
  for (const [name, code] of Object.entries(source)) {
    for (const [, names, target] of code.matchAll(/^import \{([^}]+)\} from '\.\/([^']+)\.js';/gm)) {
      assert.ok(source[target], `${name}.js imports missing ${target}.js`);
      for (const symbol of names.split(',').map(part => part.trim())) {
        const declaration = new RegExp(`^export (?:async )?(?:function|const|let|class) ${symbol}\\b`, 'm');
        assert.match(source[target], declaration, `${name}.js imports missing ${symbol} from ${target}.js`);
      }
    }
  }
});

function topLevelNames(code) {
  const names = new Set();
  for (const m of code.matchAll(/^(?:export\s+)?(?:async\s+)?function\s+([A-Za-z_$][\w$]*)/gm)) names.add(m[1]);
  for (const m of code.matchAll(/^(?:export\s+)?const\s+([A-Za-z_$][\w$]*)/gm)) names.add(m[1]);
  return names;
}

const declared = Object.fromEntries(MODULES.map((name) => [name, topLevelNames(source[name])]));
const owner = new Map();
for (const name of MODULES) {
  for (const symbol of declared[name]) {
    if (!owner.has(symbol)) owner.set(symbol, []);
    owner.get(symbol).push(name);
  }
}

function importedNames(code) {
  const imported = new Set();
  for (const m of code.matchAll(/^import\s*\{([^}]*)\}/gm)) {
    for (const part of m[1].split(',')) {
      const name = part.trim().split(/\s+as\s+/).pop().trim();
      if (name) imported.add(name);
    }
  }
  return imported;
}

test('every cross-module reference is imported in the browser module graph', () => {
  const problems = [];
  for (const name of MODULES) {
    const imported = importedNames(source[name]);
    const body = source[name]
      .replace(/\/\*[\s\S]*?\*\//g, '')
      .replace(/\/\/[^\n]*/g, '')
      .replace(/^import\b[^\n]*\n/gm, '');

    for (const [symbol, homes] of owner) {
      if (homes.length === 1 && homes[0] === name) continue;
      if (imported.has(symbol) || declared[name].has(symbol)) continue;
      const called = new RegExp(`(?<![.\\w$])${symbol}\\s*\\(`).test(body);
      const constant = /^[A-Z][A-Z0-9_]+$/.test(symbol)
        && new RegExp(`(?<![.\\w$])${symbol}(?![\\w$])`).test(body);
      if (called || constant) problems.push(`${name}.js uses ${symbol} from ${homes.join('/')} without importing it`);
    }
  }
  assert.deepEqual(problems, []);
});

/* Modules import each other in a cycle (sidebar ↔ main), so a bare call at a
   non-entry module's top level can run before `dom`/`state` bindings exist
   and throw "Cannot access 'dom' before initialization" in the browser. The
   concatenating harness cannot see that, so forbid import-time calls here. */
test('non-entry modules run no code at import time', () => {
  const problems = [];
  for (const name of MODULES) {
    if (name === 'main') continue;
    const body = source[name]
      .replace(/\/\*[\s\S]*?\*\//g, '')
      .replace(/\/\/[^\n]*/g, '');
    for (const line of body.split('\n')) {
      if (/^(?:await\s+)?[A-Za-z_$][\w$.]*\s*\(.*\)\s*;?\s*$/.test(line)) {
        problems.push(`${name}.js: ${line.trim()}`);
      }
    }
  }
  assert.deepEqual(problems, []);
});
