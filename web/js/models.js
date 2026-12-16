/* acp-connector web UI — models module. Native ES module, zero build step. */
import { EFFORTS, EFFORT_LABELS, EFFORT_ORDER, PROVIDER_ORDER, PROVIDER_SECTIONS, providerAliases, providerLabel, state } from './state.js';

export function prettifyModelId(id) {
  const tail = String(id || '').split('/').filter(Boolean).pop() || '';
  return tail
    .replace(/[-_.]+/g, ' ')
    .replace(/\s+/g, ' ')
    .trim()
    .replace(/\b([a-z])/g, (m) => m.toUpperCase());
}

export function effortFor(text) {
  const value = String(text || '');
  for (const effort of EFFORTS) {
    if (effort.re.test(value)) return effort.key;
  }
  return 'default';
}

export function stripEffort(text) {
  let out = String(text || '');
  for (let pass = 0; pass < 2; pass++) {
    let changed = false;
    for (const effort of EFFORTS) {
      if (!effort.re.test(out)) continue;
      const next = out.replace(effort.re, '').replace(/[\s\-_.:]+$/, '').replace(/\(\s*$/, '').trim();
      if (next && next !== out) {
        out = next;
        changed = true;
        break;
      }
    }
    if (!changed) break;
  }
  return out || String(text || '');
}

export function effortRank(key) {
  const idx = EFFORT_ORDER.indexOf(key);
  return idx < 0 ? 99 : idx;
}

const MODEL_GROUPS_CACHE = { models: null, snapshot: null, groups: [] };

const MODEL_FIELD_COUNT = 6;

function modelGroupsSnapshot(models) {
  const snapshot = new Array(models.length * MODEL_FIELD_COUNT);
  for (let i = 0; i < models.length; i++) {
    const model = models[i];
    const offset = i * MODEL_FIELD_COUNT;
    snapshot[offset] = model?.provider ?? '';
    snapshot[offset + 1] = model?.id ?? '';
    snapshot[offset + 2] = model?.label ?? '';
    snapshot[offset + 3] = model?.effort ?? '';
    snapshot[offset + 4] = model?.baseId ?? '';
    snapshot[offset + 5] = model?.defaultEffort ?? '';
  }
  return snapshot;
}

function modelGroupsCacheHit(models) {
  const cache = MODEL_GROUPS_CACHE;
  if (cache.models !== models) return false;
  const snapshot = cache.snapshot;
  if (!snapshot || snapshot.length !== models.length * MODEL_FIELD_COUNT) return false;
  for (let i = 0; i < models.length; i++) {
    const model = models[i];
    const offset = i * MODEL_FIELD_COUNT;
    if ((model?.provider ?? '') !== snapshot[offset]
      || (model?.id ?? '') !== snapshot[offset + 1]
      || (model?.label ?? '') !== snapshot[offset + 2]
      || (model?.effort ?? '') !== snapshot[offset + 3]
      || (model?.baseId ?? '') !== snapshot[offset + 4]
      || (model?.defaultEffort ?? '') !== snapshot[offset + 5]) return false;
  }
  return true;
}

/* Collapse `-low|-medium|-high|-xhigh` / `(Low)|(High)` variants into one row. */
export function modelGroups() {
  const models = Array.isArray(state.models) ? state.models : [];
  if (modelGroupsCacheHit(models)) return MODEL_GROUPS_CACHE.groups;
  const groups = new Map();
  for (const model of models) {
    const idEffort = effortFor(model.id);
    const labelEffort = effortFor(model.label);
    const effort = model.effort || (idEffort !== 'default' ? idEffort : labelEffort);
    const baseId = model.baseId || (idEffort !== 'default' ? stripEffort(model.id) : model.id);
    const key = `${model.provider}::${baseId}`;
    let group = groups.get(key);
    if (!group) {
      group = {
        key,
        provider: model.provider,
        baseId,
        name: '',
        aliases: providerAliases(model.provider),
        variants: new Map(),
      };
      groups.set(key, group);
    }
    if (model.defaultEffort) group.defaultEffort = model.defaultEffort;
    if (!group.variants.has(effort)) group.variants.set(effort, model);
    let label = model.label === model.id ? prettifyModelId(baseId) : model.label;
    if (labelEffort !== 'default') label = stripEffort(model.label);
    if (label) {
      const current = group.name;
      if (!current || label.length < current.length) group.name = label;
    }
  }

  const out = [];
  for (const group of groups.values()) {
    group.name = group.name || prettifyModelId(group.baseId) || group.baseId;
    group.efforts = [...group.variants.keys()].sort((a, b) => effortRank(a) - effortRank(b));
    group.haystack = [
      group.name,
      group.baseId,
      group.provider,
      PROVIDER_SECTIONS[group.provider] || '',
      providerLabel(group.provider),
      group.aliases || '',
      ...[...group.variants.values()].flatMap((model) => [model.id, model.label]),
    ].join(' ').toLowerCase();
    out.push(group);
  }

  const providerRank = (provider) => {
    const idx = PROVIDER_ORDER.indexOf(provider);
    return idx < 0 ? 99 : idx;
  };
  out.sort((a, b) => providerRank(a.provider) - providerRank(b.provider) || a.name.localeCompare(b.name));
  MODEL_GROUPS_CACHE.models = models;
  MODEL_GROUPS_CACHE.snapshot = modelGroupsSnapshot(models);
  MODEL_GROUPS_CACHE.groups = out;
  return out;
}

export function groupForSelection(selection, groups) {
  if (!selection?.provider || !selection?.model) return null;
  for (const group of groups) {
    if (group.provider !== selection.provider) continue;
    for (const model of group.variants.values()) {
      if (model.id === selection.model) return group;
    }
  }
  return null;
}

export function groupDefaultModel(group, current) {
  if (current && group.variants.has(current)) return group.variants.get(current);
  if (group.defaultEffort && group.variants.has(group.defaultEffort)) return group.variants.get(group.defaultEffort);
  if (group.variants.has('default')) return group.variants.get('default');
  const ranked = [...group.efforts].reverse().filter((key) => key !== 'default');
  for (const key of ranked) {
    const model = group.variants.get(key);
    if (model) return model;
  }
  return group.variants.values().next().value || null;
}

export function modelEffortBadge(provider, id) {
  const group = groupForSelection({ provider, model: id }, modelGroups());
  if (!group) return '';
  const entry = [...group.variants.entries()].find(([, model]) => model.id === id);
  if (!entry) return '';
  if (entry[0] === 'default') {
    if (group.defaultEffort) return EFFORT_LABELS[group.defaultEffort] || group.defaultEffort;
    return '';
  }
  return EFFORT_LABELS[entry[0]] || entry[0];
}
