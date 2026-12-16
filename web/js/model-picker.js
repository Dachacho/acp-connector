/* acp-connector web UI — model-picker module. Native ES module, zero build step. */
import { EFFORT_LABELS, PINNED_KEY, PROVIDER_SECTIONS, RECENT_KEY, RECENT_LIMIT, dom, el, modelLabel, modelPick, providerLabel, state, toast, writeList, svgIcon } from './state.js';
import { groupDefaultModel, groupForSelection, modelEffortBadge, modelGroups } from './models.js';
import { api } from './api.js';
import { changeModel } from './main.js';

export function renderModelPill() {
  if (!dom.modelPillBtn) return;
  const canPick = Boolean(state.currentThreadId) || state.drafting;
  const provider = state.selection.provider || '';
  const model = state.selection.model || '';
  dom.modelPillBtn.disabled = !canPick;
  dom.modelPillBtn.dataset.provider = provider;

  dom.modelPillBtn.classList.remove('is-unavailable');
  if (!canPick) {
    dom.modelPillLabel.textContent = 'No thread';
    dom.modelPillEffort.hidden = true;
    dom.modelPillBtn.title = 'Select a thread to pick a model';
    return;
  }
  if (!model) {
    dom.modelPillLabel.textContent = 'Choose model';
    dom.modelPillEffort.hidden = true;
    dom.modelPillBtn.title = 'Choose a model for this thread';
    return;
  }
  const group = groupForSelection({ provider, model }, modelGroups());
  dom.modelPillLabel.textContent = group ? group.name : modelLabel(provider, model);
  const badge = modelEffortBadge(provider, model)
    || (group?.efforts.filter(key => key !== 'default').length > 1 ? 'Default' : '');
  dom.modelPillEffort.textContent = badge;
  dom.modelPillEffort.hidden = !badge;
  const missing = !group && state.models.length > 0 && !state.modelsFallbackProviders.includes(provider);
  dom.modelPillBtn.classList.toggle('is-unavailable', missing);
  dom.modelPillBtn.title = `${providerLabel(provider)} · ${model}${missing ? ' · Unavailable in current catalog' : ''}`;
}

export function rememberRecent(group) {
  if (!group) return;
  const key = group.key;
  state.recentModels = [key, ...state.recentModels.filter((item) => item !== key)].slice(0, RECENT_LIMIT);
  writeList(RECENT_KEY, state.recentModels);
}

let prefWrites = Promise.resolve();

export function savePrefs(body) {
  prefWrites = prefWrites.then(() => api('/api/prefs', { method: 'PATCH', body }))
    .catch(() => toast('Could not save model preferences.', 'error'));
  return prefWrites;
}

export async function loadPrefs() {
  const prefs = await api('/api/prefs');
  if (!Array.isArray(prefs?.pinnedModels)) return;
  if (!prefs.pinnedModels.length && state.pinnedModels.length) {
    await api('/api/prefs', { method: 'PATCH', body: { pinnedModels: state.pinnedModels } });
  } else {
    state.pinnedModels = prefs.pinnedModels;
  }
  writeList(PINNED_KEY, []);
  state.defaultDelegateProvider = prefs.defaultDelegateProvider || '';
  state.defaultDelegateModel = prefs.defaultDelegateModel || '';
  state.gitProvider = prefs.gitProvider || '';
  state.gitModel = prefs.gitModel || '';
  if (modelPick.open) renderModelList();
}

export function cycleEffort() {
  const group = groupForSelection(state.selection, modelGroups());
  const keys = group?.efforts.filter(key => key !== 'default') || [];
  if (keys.length < 2) return false;
  const next = (keys.indexOf(activeGroupEffort(group)) + 1) % keys.length;
  chooseModel(group.variants.get(keys[next]), group, false);
  return true;
}

export function togglePin(group) {
  if (!group) return;
  const key = group.key;
  const pinned = state.pinnedModels.includes(key);
  state.pinnedModels = pinned
    ? state.pinnedModels.filter((item) => item !== key)
    : [key, ...state.pinnedModels].slice(0, 12);
  savePrefs({ pinnedModels: state.pinnedModels });
  renderModelList();
  toast(pinned ? `Unpinned ${group.name}` : `Pinned ${group.name}`, 'info', 1600);
}

function highlightRanges(text, parts) {
  const value = String(text ?? '');
  const lower = value.toLowerCase();
  const ranges = [];
  const add = (start, end) => {
    if (end > start) ranges.push([start, end]);
  };
  const alnum = [];
  for (let i = 0; i < lower.length; i += 1) {
    if (/[a-z0-9]/.test(lower[i])) alnum.push({ ch: lower[i], i });
  }
  const compact = alnum.map(item => item.ch).join('');
  for (const part of parts) {
    if (!part) continue;
    let from = 0;
    let found = false;
    while (true) {
      const idx = lower.indexOf(part, from);
      if (idx < 0) break;
      add(idx, idx + part.length);
      found = true;
      from = idx + part.length;
    }
    if (found) continue;
    const needle = part.replace(/[^a-z0-9]/g, '');
    if (!needle) continue;
    let fromCompact = 0;
    while (true) {
      const idx = compact.indexOf(needle, fromCompact);
      if (idx < 0) break;
      add(alnum[idx].i, alnum[idx + needle.length - 1].i + 1);
      found = true;
      fromCompact = idx + needle.length;
    }
    if (found) continue;
    let j = 0;
    const sub = [];
    for (const item of alnum) {
      if (j >= needle.length) break;
      if (item.ch === needle[j]) {
        sub.push([item.i, item.i + 1]);
        j += 1;
      }
    }
    if (j === needle.length) ranges.push(...sub);
  }
  if (!ranges.length) return [];
  ranges.sort((a, b) => a[0] - b[0]);
  const merged = [];
  for (const [start, end] of ranges) {
    const last = merged[merged.length - 1];
    if (last && start <= last[1]) last[1] = Math.max(last[1], end);
    else merged.push([start, end]);
  }
  return merged;
}

function renderHighlighted(container, text, parts) {
  const value = String(text ?? '');
  const ranges = highlightRanges(value, parts);
  container.textContent = '';
  if (!ranges.length) {
    container.textContent = value;
    return false;
  }
  const doc = container.ownerDocument || document;
  let pos = 0;
  for (const [start, end] of ranges) {
    if (start > pos) container.appendChild(doc.createTextNode(value.slice(pos, start)));
    container.appendChild(el('mark', 'mention-hit', value.slice(start, end)));
    pos = end;
  }
  if (pos < value.length) container.appendChild(doc.createTextNode(value.slice(pos)));
  return true;
}

function providerAliasMatches(group, parts) {
  const hay = [
    group.provider,
    group.aliases || '',
    providerLabel(group.provider),
    PROVIDER_SECTIONS[group.provider] || '',
  ].join(' ').toLowerCase();
  return parts.some(part => hay.includes(part));
}

export function modelRow(group, index, onMention = null, mentionEffort = null, mentionQuery = '') {
  const select = onMention || chooseModel;
  const selectedGroup = !onMention && Boolean(groupForSelection(state.selection, [group]));
  const currentEffort = selectedGroup ? activeGroupEffort(group) : '';
  const highlightParts = onMention
    ? String(mentionQuery || '').toLowerCase().split(/[^a-z0-9]+/).filter(Boolean)
    : [];
  const pinned = onMention && state.pinnedModels.includes(group.key);
  const recent = onMention && !pinned && state.recentModels.includes(group.key);
  const row = el('div', `model-row${selectedGroup ? ' is-selected' : ''}`);
  if (onMention) {
    row.classList.toggle('is-pinned', pinned);
    row.classList.toggle('is-recent', recent);
  }
  if (group.efforts.length > 4) row.classList.add('many-efforts');
  row.dataset.index = String(index);
  row.setAttribute('role', 'option');
  row.setAttribute('tabindex', '-1');
  row.setAttribute('aria-selected', selectedGroup ? 'true' : 'false');

  const glyph = selectedGroup ? svgIcon('check', 'ic model-check') : svgIcon(group.provider, 'ic model-glyph');
  row.appendChild(glyph);
  const main = el('span', 'model-row-main');
  const name = el('span', 'model-row-name');
  let nameHighlighted = false;
  if (onMention && highlightParts.length) nameHighlighted = renderHighlighted(name, group.name, highlightParts);
  else name.textContent = group.name;
  main.appendChild(name);
  main.title = group.baseId;
  row.appendChild(main);

  if (group.efforts.filter((key) => key !== 'default').length > 1) {
    const strip = el('span', 'model-efforts');
    strip.setAttribute('role', 'group');
    strip.setAttribute('aria-label', 'Effort');
    for (const key of group.efforts) {
      if (key === 'default') continue;
      const model = group.variants.get(key);
      if (!model) continue;
      const pill = el('button', `effort-pill${currentEffort === key ? ' is-on' : ''}`, EFFORT_LABELS[key] || key);
      pill.type = 'button';
      pill.dataset.effort = key;
      pill.setAttribute('aria-pressed', String(currentEffort === key));
      pill.title = `${group.name} · ${EFFORT_LABELS[key] || key}`;
      if (onMention) {
        pill.addEventListener('mousedown', (event) => {
          event.preventDefault();
          event.stopPropagation();
        });
      }
      pill.addEventListener('click', (event) => {
        event.stopPropagation();
        if (onMention) event.preventDefault();
        select(model, group);
      });
      strip.appendChild(pill);
    }
    row.appendChild(strip);
  } else {
    const only = group.efforts.find((key) => key !== 'default');
    row.appendChild(el('span', 'model-effort-static', only ? EFFORT_LABELS[only] : ''));
  }

  if (onMention) {
    const meta = el('span', 'mention-meta');
    const providerText = group.provider === 'acp'
      ? (PROVIDER_SECTIONS[group.provider] || providerLabel(group.provider))
      : providerLabel(group.provider);
    const provider = el('small', 'mention-provider');
    let highlighted = false;
    if (highlightParts.length) highlighted = renderHighlighted(provider, providerText, highlightParts);
    if (!highlighted) {
      provider.textContent = providerText;
      if (highlightParts.length && !nameHighlighted && providerAliasMatches(group, highlightParts)) {
        provider.textContent = '';
        provider.appendChild(el('mark', 'mention-hit', providerText));
      }
    }
    meta.appendChild(provider);
    if (pinned || recent) {
      const cue = el('span', `mention-cue ${pinned ? 'is-pin' : 'is-recent'}`);
      cue.title = pinned ? 'Pinned model' : 'Recently used';
      cue.setAttribute('aria-label', cue.title);
      if (pinned) {
        cue.appendChild(svgIcon('star', 'ic mention-cue-ic'));
      } else {
        cue.appendChild(el('span', 'mention-cue-dot'));
      }
      cue.appendChild(el('span', 'mention-cue-text', pinned ? 'Pinned' : 'Recent'));
      meta.appendChild(cue);
    }
    main.appendChild(meta);
  } else {
    const saved = [...group.variants.values()].find(model =>
      model.provider === state.defaultDelegateProvider && model.id === state.defaultDelegateModel);
    const worker = (!selectedGroup && saved) || groupDefaultModel(group, currentEffort);
    const isWorker = worker.provider === state.defaultDelegateProvider && worker.id === state.defaultDelegateModel;
    if (saved && !isWorker) main.appendChild(el('small', 'mention-provider', 'Worker · ' + (modelEffortBadge(saved.provider, saved.id) || 'Default')));
    const button = el('button', 'worker-btn', isWorker ? 'Worker' : 'Set worker');
    button.type = 'button';
    button.title = 'Default delegation worker · ' + worker.id;
    button.setAttribute('aria-pressed', String(isWorker));
    button.addEventListener('click', event => {
      event.stopPropagation();
      state.defaultDelegateProvider = worker.provider;
      state.defaultDelegateModel = worker.id;
      savePrefs({ defaultDelegateProvider: worker.provider, defaultDelegateModel: worker.id });
      renderModelList();
    });
    row.appendChild(button);
    const pin = el('button', `model-pin${state.pinnedModels.includes(group.key) ? ' is-on' : ''}`);
    pin.type = 'button';
    pin.title = state.pinnedModels.includes(group.key) ? 'Unpin model' : 'Pin to top';
    pin.setAttribute('aria-label', pin.title);
    pin.appendChild(svgIcon('star'));
    pin.setAttribute('aria-pressed', String(state.pinnedModels.includes(group.key)));
    pin.addEventListener('click', (event) => {
      event.stopPropagation();
      togglePin(group);
    });
    row.appendChild(pin);

  }
  row.addEventListener('click', () => {
    const active = groupDefaultModel(group, mentionEffort?.() ?? currentEffort);
    if (active) select(active, group);
  });
  if (!onMention) row.addEventListener('mouseenter', () => setModelPickActive(index, false));
  return row;
}

export function appendModelSection(list, title, groups, cursor) {
  if (!groups.length) return;
  const box = el('div', 'model-group');
  box.appendChild(el('div', 'model-group-head', title));
  for (const group of groups) box.appendChild(modelRow(group, cursor.index++));
  list.appendChild(box);
}

export function renderModelList() {
  if (!dom.modelList) return;
  const query = modelPick.query.trim().toLowerCase();
  const all = modelGroups();
  const matches = query ? all.filter((group) => group.haystack.includes(query)) : all.slice();

  const byKey = new Map(all.map((group) => [group.key, group]));
  const pinned = state.pinnedModels.map((key) => byKey.get(key)).filter(Boolean);
  const recent = state.recentModels
    .map((key) => byKey.get(key))
    .filter((group) => group && !pinned.includes(group));

  const ordered = [];
  if (!query) {
    for (const group of pinned) if (matches.includes(group)) ordered.push(group);
    for (const group of recent) if (matches.includes(group) && !ordered.includes(group)) ordered.push(group);
  }
  const rest = matches.filter((group) => !ordered.includes(group));
  for (const group of rest) ordered.push(group);

  dom.modelList.replaceChildren();
  modelPick.rows = [];
  modelPick.active = -1;
  if (dom.modelSearch) dom.modelSearch.removeAttribute('aria-activedescendant');

  if (!state.currentThreadId && !state.drafting) {
    dom.modelList.appendChild(el('div', 'model-empty', 'Select a thread to choose a model.'));
    if (dom.modelCount) dom.modelCount.textContent = '';
    return;
  }
  if (!all.length) {
    dom.modelList.appendChild(el('div', 'model-empty', 'No models available.'));
    if (dom.modelCount) dom.modelCount.textContent = '';
    return;
  }
  if (!ordered.length) {
    dom.modelList.appendChild(el('div', 'model-empty', `No models match “${modelPick.query.trim()}”.`));
    if (dom.modelCount) dom.modelCount.textContent = '0 models';
    return;
  }

  const cursor = { index: 0 };
  if (!query && pinned.length) appendModelSection(dom.modelList, 'Pinned', pinned, cursor);
  if (!query && recent.length) appendModelSection(dom.modelList, 'Recent', recent, cursor);

  const sections = new Map();
  for (const group of rest) {
    if (!sections.has(group.provider)) sections.set(group.provider, []);
    sections.get(group.provider).push(group);
  }
  for (const [provider, groups] of sections) {
    appendModelSection(dom.modelList, PROVIDER_SECTIONS[provider] || providerLabel(provider), groups, cursor);
  }

  modelPick.rows = ordered;
  const rowEls = [...dom.modelList.querySelectorAll('.model-row')];
  rowEls.forEach((rowEl, index) => {
    rowEl.dataset.index = String(index);
    rowEl.id = `model-row-${index}`;
  });
  const selectedRow = rowEls.find((rowEl) => rowEl.classList.contains('is-selected'));
  setModelPickActive(selectedRow ? Number(selectedRow.dataset.index) : 0, false);

  if (dom.modelCount) {
    const total = all.length;
    const count = query ? `${ordered.length} of ${total} models` : `${total} model${total === 1 ? '' : 's'}`;
    dom.modelCount.textContent = state.modelsFallback ? `${count} · fallback list` : count;
    const keys = el('span', 'model-keys');
    keys.append(el('kbd', '', '↑'), el('kbd', '', '↓'), el('span', '', 'Navigate'),
      el('kbd', '', '↵'), el('span', '', 'Select'));
    dom.modelCount.appendChild(keys);
  }
}

export function setModelPickActive(index, scroll = true) {
  if (!dom.modelList) return;
  const rows = [...dom.modelList.querySelectorAll('.model-row')];
  if (!rows.length) {
    modelPick.active = -1;
    if (dom.modelSearch) dom.modelSearch.removeAttribute('aria-activedescendant');
    return;
  }
  const next = Math.max(0, Math.min(index, rows.length - 1));
  modelPick.active = next;
  rows.forEach((row, i) => {
    const on = i === next;
    row.classList.toggle('is-active', on);
    row.setAttribute('aria-selected', row.classList.contains('is-selected') ? 'true' : 'false');
  });
  if (dom.modelSearch) dom.modelSearch.setAttribute('aria-activedescendant', rows[next].id || '');
  if (scroll) {
    try { rows[next].scrollIntoView({ block: 'nearest' }); } catch { /* ignore */ }
  }
}

export function moveModelPick(delta) {
  const count = dom.modelList?.querySelectorAll('.model-row').length || 0;
  if (!count) return;
  if (modelPick.active < 0) {
    setModelPickActive(0);
    return;
  }
  setModelPickActive((modelPick.active + delta + count) % count);
}

export function activeModelRow() {
  if (!dom.modelList || modelPick.active < 0) return null;
  const row = dom.modelList.querySelector(`.model-row[data-index="${modelPick.active}"]`);
  if (!row) return null;
  return modelPick.rows[modelPick.active] || null;
}

export function openModelPicker() {
  if ((!state.currentThreadId && !state.drafting) || !dom.modelPop) return;
  modelPick.open = true;
  modelPick.query = '';
  if (dom.modelSearch) dom.modelSearch.value = '';
  dom.modelPop.hidden = false;
  dom.modelPillBtn.setAttribute('aria-expanded', 'true');
  dom.modelPillBtn.classList.add('is-open');
  renderModelList();
  try { dom.modelSearch.focus({ preventScroll: true }); dom.modelSearch.select?.(); } catch { /* ignore */ }
}

export function closeModelPicker() {
  if (!modelPick.open || !dom.modelPop) return;
  modelPick.open = false;
  dom.modelPop.hidden = true;
  dom.modelPillBtn.setAttribute('aria-expanded', 'false');
  dom.modelPillBtn.classList.remove('is-open');
  modelPick.query = '';
  if (dom.modelSearch) dom.modelSearch.value = '';
}

export function toggleModelPicker() {
  if (modelPick.open) closeModelPicker();
  else openModelPicker();
}

export function chooseModel(model, group, close = true) {
  if (!model) return;
  if (close) {
    if (group) rememberRecent(group);
    closeModelPicker();
  }
  if (state.selection.provider === model.provider && state.selection.model === model.id) {
    renderModelPill();
    return;
  }
  changeModel({ provider: model.provider, model: model.id });
  if (!close && modelPick.open) renderModelList();
}

export function activeGroupEffort(group) {
  if (!group) return '';
  for (const [key, model] of group.variants.entries()) {
    if (model.provider === state.selection.provider && model.id === state.selection.model) {
      if (key === 'default' && group.defaultEffort && group.variants.has(group.defaultEffort)) {
        return group.defaultEffort;
      }
      return key;
    }
  }
  return '';
}

export function handleModelSearchKey(event) {
  if (event.key === 'ArrowDown') {
    event.preventDefault();
    moveModelPick(1);
    return;
  }
  if (event.key === 'ArrowUp') {
    event.preventDefault();
    moveModelPick(-1);
    return;
  }
  if (event.key === 'Enter') {
    event.preventDefault();
    const group = activeModelRow();
    if (!group) return;
    const model = groupDefaultModel(group, activeGroupEffort(group));
    if (model) chooseModel(model, group);
    return;
  }
  if (event.key === 'Escape') {
    event.preventDefault();
    event.stopPropagation();
    closeModelPicker();
    dom.prompt?.focus();
    return;
  }
  if ((event.key === 'ArrowLeft' || event.key === 'ArrowRight')
    && (!dom.modelSearch?.value || event.altKey)) {
    const group = activeModelRow();
    if (!group) return;
    const keys = group.efforts.filter((key) => key !== 'default');
    if (keys.length < 2) return;
    event.preventDefault();
    const current = activeGroupEffort(group);
    const from = keys.indexOf(current);
    const step = event.key === 'ArrowRight' ? 1 : -1;
    const nextKey = keys[(from < 0 ? 0 : (from + step + keys.length) % keys.length)];
    const model = group.variants.get(nextKey);
    if (model) chooseModel(model, group, false);
  }
}
