import { dom, state, readStored, writeStored } from './state.js';
import { modelGroups, groupDefaultModel } from './models.js';
import { modelRow, rememberRecent } from './model-picker.js';

let mentionChoices = [];
let mentionIndex = 0;
let mentionStart = 0;
let explicitChoice = false;
let effort = '';

export function storeMentions(refs) {
  if (state.drafting && state.draft) state.draft.mentions = refs;
  else if (state.currentThreadId) writeStored('acp-connector.mentions.' + state.currentThreadId, refs.length ? JSON.stringify(refs) : '');
}

export function submittedMentions(text) {
  let refs = state.draft?.mentions || [];
  if (!state.drafting && state.currentThreadId) {
    try { refs = JSON.parse(readStored('acp-connector.mentions.' + state.currentThreadId) || '[]'); }
    catch { return []; }
  }
  const present = new Set(text.split(/\s+/).filter(word => word.startsWith('@')).map(word => word.replace(/[,.!?:;)\]}]+$/, '')));
  return Array.isArray(refs) ? refs.filter(ref => present.has(ref?.token)) : [];
}

export function mentionGroups(query) {
  const priority = [...state.pinnedModels, ...state.recentModels];
  const rank = group => {
    const i = priority.indexOf(group.key);
    return i < 0 ? priority.length : i;
  };
  const parts = query.toLowerCase().split(/[^a-z0-9]+/).filter(Boolean);
  const matches = (group, part) => {
    if (group.haystack.includes(part)) return true;
    let i = 0;
    for (const char of group.baseId.toLowerCase()) {
      if (char === part[i] && ++i === part.length) return true;
    }
    return false;
  };
  const needle = parts.join('');
  function score(group) {
    if (!needle) return 0;
    const names = [group.name, group.baseId.split('/').pop()].map(name => name.toLowerCase().replace(/[^a-z0-9]/g, ''));
    if (names.includes(needle)) return 0;
    if (names.some(name => name.startsWith(needle))) return 1;
    if (names.some(name => name.includes(needle))) return 2;
    if (parts.every(part => group.haystack.includes(part))) return 3;
    return parts.every(part => matches(group, part)) ? 4 : Infinity;
  }
  return modelGroups().map(group => ({ group, score: score(group), rank: rank(group) }))
    .filter(item => Number.isFinite(item.score))
    .sort((a, b) => a.score - b.score || a.rank - b.rank)
    .map(item => item.group);
}

export function closeMentions() {
  if (dom.mentionPop.hidden) return;
  explicitChoice = false;
  effort = '';
  mentionChoices = [];
  dom.mentionPop.hidden = true;
  dom.mentionPop.replaceChildren();
  dom.prompt.setAttribute('aria-controls', 'slashPop');
  dom.prompt.setAttribute('aria-expanded', 'false');
  dom.prompt.removeAttribute('aria-activedescendant');
}

function insertMention(model, group) {
  const input = dom.prompt;
  const refs = submittedMentions(input.value);
  const slug = group.baseId.split('/').pop().toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '');
  const selectedEffort = [...group.variants].find(([, variant]) => variant.id === model.id)?.[0];
  const base = '@' + (slug || group.provider) + (selectedEffort && selectedEffort !== 'default' ? '-' + selectedEffort : '');
  let token = base;
  for (let i = 2; refs.some(ref => ref.token === token && (ref.model !== model.id || ref.provider !== model.provider)); i++) {
    token = base + '-' + i;
  }
  if (!refs.some(ref => ref.token === token)) refs.push({ token, provider: model.provider, model: model.id, label: model.label });
  storeMentions(refs);
  rememberRecent(group);
  input.setRangeText(token + ' ', mentionStart, input.selectionStart, 'end');
  closeMentions();
  input.focus();
  input.dispatchEvent(new Event('input', { bubbles: true }));
}

function highlightMention(index, scroll = true) {
  const rows = dom.mentionPop.children;
  const previous = rows[mentionIndex];
  previous?.classList.remove('is-active');
  previous?.setAttribute('aria-selected', 'false');
  const oldPill = previous?.querySelector('.is-on');
  oldPill?.classList.remove('is-on');
  oldPill?.setAttribute('aria-pressed', 'false');
  mentionIndex = (index + rows.length) % rows.length;
  const row = rows[mentionIndex];
  row.classList.add('is-active');
  row.setAttribute('aria-selected', 'true');
  const group = mentionChoices[mentionIndex];
  const selected = groupDefaultModel(group, effort);
  for (const pill of row.querySelectorAll('.effort-pill')) {
    const active = group.variants.get(pill.dataset.effort) === selected;
    pill.classList.toggle('is-on', active);
    pill.setAttribute('aria-pressed', String(active));
  }
  dom.prompt.setAttribute('aria-activedescendant', row.id);
  if (scroll) row.scrollIntoView({ block: 'nearest' });
}

export function updateMentions() {
  const input = dom.prompt;
  const match = /(?:^|\s)@([^\s@]*)$/.exec(input.value.slice(0, input.selectionStart));
  if (!match) return closeMentions();
  const start = input.selectionStart - match[1].length - 1;
  if (start !== mentionStart) closeMentions();
  mentionStart = start;
  const choices = mentionGroups(match[1]);
  const pop = dom.mentionPop;
  const old = mentionChoices[mentionIndex];
  const keep = explicitChoice ? choices.indexOf(old) : -1;
  if (keep < 0) {
    explicitChoice = false;
    effort = '';
  }
  const rows = new Map(mentionChoices.map((group, i) => [group, pop.children[i]]));
  mentionChoices = choices;
  if (!choices.length) {
    pop.textContent = 'No matching models';
    input.removeAttribute('aria-activedescendant');
  } else {
    if (!rows.size) pop.replaceChildren();
    const remaining = new Set(choices);
    for (const [group, row] of rows) {
      if (!remaining.has(group)) row.remove();
    }
    choices.forEach((group, index) => {
      let row = rows.get(group);
      if (!row) {
        row = modelRow(group, index, insertMention, () => mentionChoices[mentionIndex] === group ? effort : '');
        row.addEventListener('mousedown', event => event.preventDefault());
        row.addEventListener('mousemove', () => {
          const i = mentionChoices.indexOf(group);
          if (i === mentionIndex || i < 0) return;
          explicitChoice = true;
          effort = '';
          highlightMention(i, false);
        });
      }
      row.id = 'mention-' + index;
      row.dataset.index = String(index);
      if (pop.children[index] !== row) pop.insertBefore(row, pop.children[index] || null);
    });
    mentionIndex = Math.max(0, choices.indexOf(old));
  }
  pop.hidden = false;
  input.setAttribute('aria-controls', 'mentionPop');
  input.setAttribute('aria-expanded', 'true');
  if (choices.length) highlightMention(Math.max(0, keep));
}

export function handleMentionKey(event) {
  if (!dom.mentionPop || dom.mentionPop.hidden) return false;
  const group = mentionChoices[mentionIndex];
  const keys = group?.efforts.filter(key => key !== 'default') || [];
  if (event.key === 'Escape') {
    closeMentions();
  } else if (!group) {
    closeMentions();
    return false;
  } else if (event.key === 'ArrowDown' || event.key === 'ArrowUp') {
    explicitChoice = true;
    effort = '';
    highlightMention(mentionIndex + (event.key === 'ArrowDown' ? 1 : -1));
  } else if (['ArrowLeft', 'ArrowRight'].includes(event.key) && keys.length > 1 &&
      !event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey) {
    const current = keys.findIndex(key => group.variants.get(key) === groupDefaultModel(group, effort));
    const start = current < 0 && event.key === 'ArrowLeft' ? 0 : current;
    effort = keys[(start + keys.length + (event.key === 'ArrowRight' ? 1 : -1)) % keys.length];
    explicitChoice = true;
    highlightMention(mentionIndex);
  } else if (event.key === 'Enter' || event.key === 'Tab') {
    insertMention(groupDefaultModel(group, effort), group);
  } else {
    if (['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(event.key)) closeMentions();
    return false;
  }
  event.preventDefault();
  event.stopPropagation();
  return true;
}
