import test from 'node:test';
import assert from 'node:assert/strict';

import { loadApp } from './harness.mjs';

const app = loadApp();

function keyEvent(overrides = {}) {
  return {
    key: 'N',
    code: 'KeyN',
    altKey: false,
    shiftKey: false,
    metaKey: false,
    ctrlKey: false,
    ...overrides,
  };
}

test('new-thread hint avoids browser-reserved Cmd/Ctrl+N', () => {
  assert.equal(app.NEW_THREAD_HINT, 'Alt+Shift+N');
});

test('Alt/Option+Shift+N is accepted even when the key value is a dead-key glyph', () => {
  const chord = { altKey: true, shiftKey: true };
  assert.equal(app.isNewThreadShortcut(keyEvent(chord)), true);
  assert.equal(app.isNewThreadShortcut(keyEvent({ ...chord, key: 'Dead' })), true);
  assert.equal(app.isNewThreadShortcut(keyEvent({ ...chord, key: '˜' })), true);
  /* Synthetic/harness events without a code still match the letter key. */
  assert.equal(app.isNewThreadShortcut(keyEvent({ ...chord, key: 'n', code: '' })), true);
});

test('plain Option+N is left alone so macOS dead-key accents still type', () => {
  assert.equal(app.isNewThreadShortcut(keyEvent({ altKey: true, key: 'Dead' })), false);
  assert.equal(app.isNewThreadShortcut(keyEvent({ altKey: true, key: '˜' })), false);
  assert.equal(app.isNewThreadShortcut(keyEvent({ key: 'n' })), false);
});

test('browser-reserved Cmd/Ctrl+N and Cmd/Ctrl+Shift+N are ignored in normal tabs', () => {
  assert.equal(app.isNewThreadShortcut(keyEvent({ metaKey: true })), false);
  assert.equal(app.isNewThreadShortcut(keyEvent({ ctrlKey: true })), false);
  assert.equal(app.isNewThreadShortcut(keyEvent({ metaKey: true, shiftKey: true })), false);
  assert.equal(app.isNewThreadShortcut(keyEvent({ ctrlKey: true, shiftKey: true })), false);
  assert.equal(app.isNewThreadShortcut(keyEvent({ altKey: true, shiftKey: true, metaKey: true })), false);
  assert.equal(app.isNewThreadShortcut(keyEvent({ altKey: true, shiftKey: true, ctrlKey: true })), false);
  assert.equal(app.isNewThreadShortcut(keyEvent({ altKey: true, shiftKey: true, code: 'KeyM', key: 'M' })), false);
});

test('Cmd/Ctrl+N remains a fallback inside a standalone PWA window', () => {
  const original = app.window.matchMedia;
  app.window.matchMedia = (query) => ({ matches: query === '(display-mode: standalone)' });
  try {
    assert.equal(app.isNewThreadShortcut(keyEvent({ metaKey: true })), true);
    assert.equal(app.isNewThreadShortcut(keyEvent({ ctrlKey: true })), true);
    assert.equal(app.isNewThreadShortcut(keyEvent({ metaKey: true, shiftKey: true })), false);
    assert.equal(app.isNewThreadShortcut(keyEvent({ metaKey: true, altKey: true })), false);
  } finally {
    app.window.matchMedia = original;
  }
});

test('new-thread shortcut is allowed in the main prompt but not in other inputs', () => {
  const prompt = app.document.createElement('textarea');
  const rename = app.document.createElement('input');
  const search = app.document.createElement('input');
  const modal = app.document.createElement('textarea');
  const editable = app.document.createElement('div');
  editable.isContentEditable = true;
  app.dom.prompt = prompt;
  assert.equal(app.isEditableTarget(prompt), false);
  assert.equal(app.isEditableTarget(rename), true);
  assert.equal(app.isEditableTarget(search), true);
  assert.equal(app.isEditableTarget(modal), true);
  assert.equal(app.isEditableTarget(editable), true);
  assert.equal(app.isEditableTarget(null), false);
  delete app.dom.prompt;
});
