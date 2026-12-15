import { dom, state, readStored, writeStored } from './state.js';
import { modelGroups, groupDefaultModel } from './models.js';
import { modelRow, rememberRecent } from './model-picker.js';

let mentionChoices = [];
let mentionIndex = 0;
let mentionStart = 0;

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
  return modelGroups().filter(group => parts.every(part => matches(group, part)))
    .sort((a, b) => rank(a) - rank(b));
}

export function closeMentions() {
  if (!mentionChoices.length) return;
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
  const effort = [...group.variants].find(([, variant]) => variant.id === model.id)?.[0];
  const base = '@' + (slug || group.provider) + (effort && effort !== 'default' ? '-' + effort : '');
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

function highlightMention(index) {
  const rows = dom.mentionPop.children;
  rows[mentionIndex]?.classList.remove('is-active');
  mentionIndex = (index + rows.length) % rows.length;
  const row = rows[mentionIndex];
  row.classList.add('is-active');
  dom.prompt.setAttribute('aria-activedescendant', row.id);
  row.scrollIntoView({ block: 'nearest' });
}

export function updateMentions() {
  closeMentions();
  const input = dom.prompt;
  const match = /(?:^|\s)@([^\s@]*)$/.exec(input.value.slice(0, input.selectionStart));
  if (!match) return;
  mentionStart = input.selectionStart - match[1].length - 1;
  mentionChoices = mentionGroups(match[1]);
  if (!mentionChoices.length) return;
  const pop = dom.mentionPop;
  mentionChoices.forEach((group, index) => {
    const row = modelRow(group, index, insertMention);
    row.id = 'mention-' + index;
    row.addEventListener('mousedown', event => event.preventDefault());
    pop.appendChild(row);
  });
  pop.hidden = false;
  input.setAttribute('aria-controls', 'mentionPop');
  input.setAttribute('aria-expanded', 'true');
  highlightMention(0);
}

export function handleMentionKey(event) {
  if (!mentionChoices.length) return false;
  if (event.key === 'ArrowDown' || event.key === 'ArrowUp') {
    highlightMention(mentionIndex + (event.key === 'ArrowDown' ? 1 : -1));
  } else if (event.key === 'Enter' || event.key === 'Tab') {
    const group = mentionChoices[mentionIndex];
    insertMention(groupDefaultModel(group, ''), group);
  } else if (event.key === 'Escape') closeMentions();
  else {
    if (['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(event.key)) closeMentions();
    return false;
  }
  event.preventDefault();
  event.stopPropagation();
  return true;
}
