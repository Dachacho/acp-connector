import { dom, state, el, readStored, writeStored } from './state.js';
import { groupDefaultModel, modelGroups } from './models.js';
import { modelRow, rememberRecent } from './model-picker.js';

let mentionChoices = [];
let mentionIndex = 0;
let mentionStart = 0;
let explicitChoice = false;
let effort = '';
let queryEffort = '';
let lastRowQuery = null;
let lastMentionValue = null;

const MENTION_EFFORT_ALIASES = {
  low: 'low',
  med: 'medium',
  medium: 'medium',
  high: 'high',
  xhigh: 'xhigh',
  'x-high': 'xhigh',
  'extra-high': 'xhigh',
  max: 'max',
  maximum: 'max',
  ultra: 'ultra',
  persistent: 'persistent',
  persist: 'persistent',
  default: 'default',
};

const EFFORT_SUFFIX_RE = /^(.+?)[-_.\s/](x-high|extra-high|xhigh|maximum|medium|persistent|default|persist|ultra|high|low|med|max)$/i;

export function parseMentionQuery(query) {
  const raw = String(query || '').toLowerCase();
  const match = EFFORT_SUFFIX_RE.exec(raw);
  if (!match) return { raw, base: raw, effort: '' };
  const base = match[1].replace(/[-_.\s/]+$/g, '');
  const effortKey = MENTION_EFFORT_ALIASES[match[2].toLowerCase()] || '';
  if (!base || !effortKey) return { raw, base: raw, effort: '' };
  return { raw, base, effort: effortKey };
}

function storedMentionRefs() {
  if (state.drafting && state.draft) return Array.isArray(state.draft.mentions) ? state.draft.mentions : [];
  if (!state.currentThreadId) return [];
  try {
    const parsed = JSON.parse(readStored('acp-connector.mentions.' + state.currentThreadId) || '[]');
    return Array.isArray(parsed) ? parsed : [];
  } catch {
    return [];
  }
}

export function storeMentions(refs) {
  if (state.drafting && state.draft) state.draft.mentions = refs;
  else if (state.currentThreadId) writeStored('acp-connector.mentions.' + state.currentThreadId, refs.length ? JSON.stringify(refs) : '');
}

const MENTION_TOKEN_RE = /(^|[^\p{L}\p{N}_@])@([A-Za-z0-9][A-Za-z0-9_-]*)/gu;

export function submittedMentions(text) {
  const refs = storedMentionRefs();
  const present = new Set();
  const source = String(text || '');
  MENTION_TOKEN_RE.lastIndex = 0;
  let match;
  while ((match = MENTION_TOKEN_RE.exec(source))) present.add('@' + match[2]);
  return refs.filter(ref => ref && present.has(ref.token));
}

function queryParts(query) {
  return String(query || '').toLowerCase().split(/[^a-z0-9]+/).filter(Boolean);
}

function normalizeSearch(value) {
  return String(value || '').toLowerCase().replace(/[^a-z0-9]/g, '');
}

function isSubsequence(needle, haystack) {
  if (!needle) return true;
  if (needle.length > haystack.length) return false;
  let i = 0;
  for (let j = 0; j < haystack.length && i < needle.length; j += 1) {
    if (haystack[j] === needle[i]) i += 1;
  }
  return i === needle.length;
}

function matchGroups(query) {
  const parts = queryParts(query);
  const needle = parts.join('');
  const priority = [...state.pinnedModels, ...state.recentModels];
  const rank = group => {
    const i = priority.indexOf(group.key);
    return i < 0 ? priority.length : i;
  };
  const items = [];
  for (const group of modelGroups()) {
    const names = [group.name, String(group.baseId || '').split('/').pop()].map(normalizeSearch).filter(Boolean);
    let score = Infinity;
    if (!needle) {
      score = 0;
    } else if (names.includes(needle)) {
      score = 0;
    } else if (names.some(name => name.startsWith(needle))) {
      score = 1;
    } else if (names.some(name => name.includes(needle))) {
      score = 2;
    } else if (parts.every(part => group.haystack.includes(part))) {
      score = 3;
    } else {
      const baseId = String(group.baseId || '').toLowerCase();
      const compactBase = normalizeSearch(baseId);
      const matchesPart = (part) => {
        if (group.haystack.includes(part)) return true;
        if (isSubsequence(part, baseId)) return true;
        const compactPart = normalizeSearch(part);
        return names.some(name => isSubsequence(compactPart, name)) || isSubsequence(compactPart, compactBase);
      };
      if (parts.every(matchesPart)) score = 4;
    }
    if (Number.isFinite(score)) items.push({ group, score });
  }
  items.sort((a, b) => a.score - b.score || rank(a.group) - rank(b.group));
  return {
    groups: items.map(item => item.group),
    exact: needle.length > 0 && items.some(item => item.score === 0),
  };
}

function supportsEffort(group, effortKey) {
  if (!effortKey) return true;
  if (effortKey === 'default') return true;
  return group.variants.has(effortKey);
}

export function resolveMentionQuery(query) {
  const raw = String(query || '');
  const direct = matchGroups(raw);
  if (direct.exact) return { raw, base: raw, effort: '', groups: direct.groups };
  const parsed = parseMentionQuery(raw);
  if (!parsed.effort) return { raw, base: raw, effort: '', groups: direct.groups };
  const base = matchGroups(parsed.base);
  const groups = base.groups.filter(group => supportsEffort(group, parsed.effort));
  return {
    raw,
    base: parsed.base,
    effort: groups.length ? parsed.effort : '',
    groups,
  };
}

export function mentionGroups(query) {
  return resolveMentionQuery(query).groups;
}

function mentionListEl() {
  if (dom.mentionList) return dom.mentionList;
  const pop = dom.mentionPop;
  if (!pop) return null;
  let list = pop.querySelector ? pop.querySelector('.mention-list') : null;
  if (!list) {
    list = el('div', 'mention-list');
    list.id = 'mentionList';
    pop.insertBefore(list, pop.children?.[0] || null);
  }
  dom.mentionList = list;
  return list;
}

function mentionFootEl() {
  if (dom.mentionFoot) return dom.mentionFoot;
  const pop = dom.mentionPop;
  if (!pop) return null;
  let foot = pop.querySelector ? pop.querySelector('.mention-foot') : null;
  if (!foot) {
    foot = el('div', 'mention-foot');
    foot.id = 'mentionFoot';
    foot.hidden = true;
    pop.appendChild(foot);
  }
  dom.mentionFoot = foot;
  return foot;
}

function buildHint(kbds, label) {
  const hint = el('span', 'mention-hint');
  for (const key of kbds) {
    if (key.startsWith('/')) hint.appendChild(el('span', 'mention-hint-sep', key.slice(1)));
    else hint.appendChild(el('kbd', '', key));
  }
  hint.appendChild(el('span', 'mention-hint-label', label));
  return hint;
}

function updateMentionFoot(group) {
  const foot = mentionFootEl();
  if (!foot) return;
  if (!group) {
    foot.replaceChildren();
    foot.hidden = true;
    return;
  }
  const effortKeys = group.efforts.filter(key => key !== 'default');
  foot.replaceChildren();
  foot.appendChild(buildHint(['↑', '↓'], 'select'));
  if (effortKeys.length > 1) foot.appendChild(buildHint(['←', '→'], 'effort'));
  foot.appendChild(buildHint(['↵', '/Tab'], 'insert'));
  foot.appendChild(buildHint(['Esc'], 'close'));
  foot.hidden = false;
}

export function closeMentions() {
  const wasOpen = Boolean(dom.mentionPop && !dom.mentionPop.hidden);
  explicitChoice = false;
  effort = '';
  queryEffort = '';
  lastRowQuery = null;
  mentionChoices = [];
  mentionIndex = 0;
  if (dom.prompt && typeof dom.prompt.value === 'string') lastMentionValue = dom.prompt.value;
  if (wasOpen) {
    dom.mentionPop.hidden = true;
    const list = mentionListEl();
    if (list) list.replaceChildren();
    const foot = mentionFootEl();
    if (foot) {
      foot.replaceChildren();
      foot.hidden = true;
    }
    if (dom.prompt) {
      dom.prompt.setAttribute('aria-controls', 'slashPop');
      dom.prompt.setAttribute('aria-expanded', 'false');
      dom.prompt.removeAttribute('aria-activedescendant');
    }
  }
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
  const cursor = typeof input.selectionStart === 'number' ? input.selectionStart : input.value.length;
  const after = input.value.slice(cursor);
  const needsSpace = !after || !/[\s)\]},.;:!?'"]/.test(after.charAt(0));
  input.setRangeText(token + (needsSpace ? ' ' : ''), mentionStart, cursor, 'end');
  closeMentions();
  input.focus();
  input.dispatchEvent(new Event('input', { bubbles: true }));
}

function ensureMentionRowVisible(row) {
  const list = mentionListEl();
  if (!list || !row) return;
  const rowRect = row.getBoundingClientRect?.();
  const listRect = list.getBoundingClientRect?.();
  if (rowRect && listRect && list.clientHeight > 0) {
    const pad = 6;
    if (rowRect.top < listRect.top + pad) list.scrollTop -= listRect.top + pad - rowRect.top;
    else if (rowRect.bottom > listRect.bottom - pad) list.scrollTop += rowRect.bottom - (listRect.bottom - pad);
    return;
  }
  try { row.scrollIntoView?.({ block: 'nearest', inline: 'nearest' }); } catch { /* ignore */ }
}

function highlightMention(index, scroll = true) {
  const list = mentionListEl();
  if (!list) return;
  const rows = [...list.querySelectorAll('.model-row')];
  if (!rows.length) return;
  const previous = rows[mentionIndex];
  previous?.classList.remove('is-active');
  previous?.setAttribute('aria-selected', 'false');
  const oldPill = previous?.querySelector('.is-on');
  oldPill?.classList.remove('is-on');
  oldPill?.setAttribute('aria-pressed', 'false');
  mentionIndex = ((index % rows.length) + rows.length) % rows.length;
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
  updateMentionFoot(group);
  dom.prompt.setAttribute('aria-activedescendant', row.id);
  if (scroll) ensureMentionRowVisible(row);
}

function isEditingExistingMention(input, start, cursor, previousText) {
  const text = String(input.value || '');
  let end = start + 1;
  while (end < text.length && /[A-Za-z0-9_-]/.test(text[end])) end += 1;
  const fullWord = text.slice(start, end).toLowerCase();
  if (fullWord.length < 2 || !fullWord.startsWith('@')) return false;
  const refs = storedMentionRefs();
  if (!refs.some(ref => typeof ref?.token === 'string' && ref.token.toLowerCase() === fullWord)) return false;
  if (cursor < end) return true;
  if (cursor !== end || typeof previousText !== 'string') return false;
  if (previousText.length !== text.length + 1 || !previousText.startsWith(text)) return false;
  if (!/\s/.test(previousText[text.length])) return false;
  const lower = text.toLowerCase();
  const isTokenChar = /[a-z0-9_-]/;
  let count = 0;
  let idx = 0;
  while ((idx = lower.indexOf(fullWord, idx)) >= 0) {
    const before = idx > 0 ? lower[idx - 1] : '';
    const after = lower[idx + fullWord.length] || '';
    if (!isTokenChar.test(before) && !isTokenChar.test(after)) count += 1;
    idx += fullWord.length;
  }
  return count === 1;
}

export function updateMentions() {
  const input = dom.prompt;
  if (!input || !dom.mentionPop) return;
  const value = String(input.value || '');
  const previousText = lastMentionValue;
  lastMentionValue = value;
  const cursor = typeof input.selectionStart === 'number' ? input.selectionStart : value.length;
  const before = value.slice(0, cursor);
  const match = /(?:^|[^\p{L}\p{N}_@])@([\p{L}\p{N}._/+:-]*)$/u.exec(before);
  if (!match) return closeMentions();
  const rawQuery = match[1];
  const start = cursor - rawQuery.length - 1;
  if (isEditingExistingMention(input, start, cursor, previousText)) {
    if (!dom.mentionPop.hidden) closeMentions();
    return;
  }
  if (start !== mentionStart) closeMentions();
  mentionStart = start;
  const previousQueryEffort = queryEffort;
  const resolved = resolveMentionQuery(rawQuery);
  const choices = resolved.groups;
  const highlightQuery = resolved.effort ? resolved.base : rawQuery;
  const previousHighlightQuery = lastRowQuery;
  lastRowQuery = highlightQuery;
  queryEffort = resolved.effort || '';
  const pop = dom.mentionPop;
  const list = mentionListEl();
  const foot = mentionFootEl();
  const old = mentionChoices[mentionIndex];
  const keep = explicitChoice ? choices.indexOf(old) : -1;
  if (keep < 0) explicitChoice = false;
  if (queryEffort !== previousQueryEffort) effort = queryEffort;
  else if (keep < 0) effort = queryEffort;

  const previousChoices = mentionChoices;
  const existingRows = list ? [...list.querySelectorAll('.model-row')] : [];
  const rows = new Map();
  if (list && previousHighlightQuery === highlightQuery) {
    previousChoices.forEach((group, i) => {
      if (existingRows[i]) rows.set(group, existingRows[i]);
    });
  }
  mentionChoices = choices;

  if (!choices.length) {
    if (list) list.replaceChildren(el('div', 'mention-empty', 'No matching models'));
    if (foot) {
      foot.replaceChildren();
      foot.hidden = true;
    }
    input.removeAttribute('aria-activedescendant');
    pop.hidden = false;
    input.setAttribute('aria-controls', 'mentionPop');
    input.setAttribute('aria-expanded', 'true');
    return;
  }
  if (!list) return;
  if (!rows.size) list.replaceChildren();
  const remaining = new Set(choices);
  for (const [group, row] of rows) {
    if (!remaining.has(group)) row.remove();
  }
  choices.forEach((group, index) => {
    let row = rows.get(group);
    if (!row) {
      row = modelRow(group, index, insertMention, () => (
        mentionChoices[mentionIndex] === group ? effort : (queryEffort || '')
      ), highlightQuery);
      row.addEventListener('mousedown', event => event.preventDefault());
      row.addEventListener('mousemove', () => {
        const i = mentionChoices.indexOf(group);
        if (i === mentionIndex || i < 0) return;
        explicitChoice = true;
        effort = queryEffort || '';
        highlightMention(i, false);
      });
    }
    row.id = 'mention-' + index;
    row.dataset.index = String(index);
    if (list.children[index] !== row) list.insertBefore(row, list.children[index] || null);
  });
  mentionIndex = Math.max(0, choices.indexOf(old));
  pop.hidden = false;
  input.setAttribute('aria-controls', 'mentionPop');
  input.setAttribute('aria-expanded', 'true');
  highlightMention(Math.max(0, keep));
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
    effort = queryEffort || '';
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
