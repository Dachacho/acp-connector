/* acp-connector web UI — usage module. Native ES module, zero build step. */
import { PROVIDER_ORDER, bucketTotal, clampPercent, providerLabel, state } from './state.js';
import { pick, toCount } from './normalize.js';

/* --------------------------------------------------------------- helpers */

export function normalizeUsageBucket(raw) {
  const obj = raw && typeof raw === 'object' ? raw : {};
  return {
    turns: toCount(pick(obj, 'turns', 'turnCount', 'turn_count')),
    inputTokens: toCount(pick(obj, 'inputTokens', 'input_tokens')),
    outputTokens: toCount(pick(obj, 'outputTokens', 'output_tokens')),
    cachedReadTokens: toCount(pick(obj, 'cachedReadTokens', 'cached_read_tokens')),
    cachedWriteTokens: toCount(pick(obj, 'cachedWriteTokens', 'cached_write_tokens')),
    thoughtTokens: toCount(pick(obj, 'thoughtTokens', 'thought_tokens')),
    totalTokens: toCount(pick(obj, 'totalTokens', 'total_tokens')),
    costUsd: Number(pick(obj, 'costUsd', 'cost_usd')) || 0,
  };
}

export function normalizeUsageSummary(raw) {
  const obj = raw && typeof raw === 'object' ? raw : {};
  const src = obj.providers && typeof obj.providers === 'object' ? obj.providers : {};
  const providers = {};
  for (const name of PROVIDER_ORDER) {
    const entry = src[name] && typeof src[name] === 'object' ? src[name] : {};
    const tierRaw = entry.tier && typeof entry.tier === 'object' ? entry.tier : null;
    providers[name] = {
      tier: tierRaw && (tierRaw.name || tierRaw.id)
        ? {
          name: String(tierRaw.name || ''),
          id: String(tierRaw.id || ''),
          upgradeUri: String(tierRaw.upgradeUri || tierRaw.upgrade_uri || ''),
        }
        : null,
      quota: normalizeQuotaInfo(entry.quota),
      today: normalizeUsageBucket(entry.today),
      week: normalizeUsageBucket(entry.week),
      allTime: normalizeUsageBucket(entry.allTime ?? entry.all_time),
    };
  }
  return {
    providers,
  };
}

export function normalizeQuotaWindow(raw) {
  const obj = raw && typeof raw === 'object' ? raw : null;
  if (!obj) return null;
  const usedRaw = Number(pick(obj, 'usedPercent', 'used_percent'));
  const remainingRaw = Number(pick(obj, 'remainingPercent', 'remaining_percent'));
  let used = Number.isFinite(usedRaw) ? usedRaw : (Number.isFinite(remainingRaw) ? 100 - remainingRaw : 0);
  used = clampPercent(used);
  let remaining = Number.isFinite(remainingRaw) ? remainingRaw : 100 - used;
  remaining = clampPercent(remaining);
  return {
    label: String(pick(obj, 'label', 'name') || 'Quota'),
    usedPercent: used,
    remainingPercent: remaining,
    limited: Boolean(obj.limited),
    resetsAt: Math.max(0, Number(pick(obj, 'resetsAt', 'resets_at')) || 0),
  };
}

export function normalizeQuotaBudget(raw) {
  const obj = raw && typeof raw === 'object' ? raw : null;
  if (!obj) return null;
  return {
    id: String(obj.id || ''),
    limitUsd: Math.max(0, Number(pick(obj, 'limitUsd', 'limit_usd', 'limit')) || 0),
    spentUsd: Math.max(0, Number(pick(obj, 'spentUsd', 'spent_usd', 'spent')) || 0),
    resetsAt: Math.max(0, Number(pick(obj, 'resetsAt', 'resets_at')) || 0),
  };
}

export function normalizeQuotaInfo(raw) {
  const obj = raw && typeof raw === 'object' ? raw : null;
  if (!obj) return null;
  const windows = Array.isArray(obj.windows) ? obj.windows.map(normalizeQuotaWindow).filter(Boolean) : [];
  const budgets = Array.isArray(obj.budgets) ? obj.budgets.map(normalizeQuotaBudget).filter(Boolean) : [];
  const plan = String(obj.plan || '').trim();
  const usageUrl = String(pick(obj, 'usageUrl', 'usageURL', 'usage_url') || '').trim();
  if (!plan && windows.length === 0 && budgets.length === 0 && !usageUrl) return null;
  return {
    provider: String(obj.provider || ''),
    plan,
    source: String(obj.source || ''),
    usageUrl,
    windows,
    budgets,
    fetchedAt: Number(pick(obj, 'fetchedAt', 'fetched_at')) || 0,
  };
}

export function quotaMeterState(window) {
  if (!window) return '';
  const remaining = Number(window.remainingPercent);
  const left = Number.isFinite(remaining) ? remaining : 0;
  if (window.limited || left <= 5) return 'danger';
  if (left <= 20) return 'warn';
  return '';
}

/* Visible meter text must say the percent is what's left, not what's used:
   a bare "4%" reads as easily as 4% used. Tier entries have no window
   percent, so they keep showing the plan name. */
export function quotaMeterValue(entry) {
  if (!entry) return '';
  if (entry.kind === 'tier') return entry.plan || shortQuotaLabel(entry.label);
  return `${Math.round(clampPercent(entry.remaining))}% left`;
}

export function quotaMeterEntries(summary) {
  const out = [];
  for (const name of PROVIDER_ORDER) {
    const quota = summary?.providers?.[name]?.quota;
    if (!quota) continue;
    if (quota.windows?.length) {
      for (const window of quota.windows) {
        out.push({
          provider: name,
          plan: quota.plan || '',
          kind: 'window',
          label: window.label,
          remaining: window.remainingPercent,
          resetsAt: window.resetsAt,
          state: quotaMeterState(window),
          valueLabel: `${Math.round(clampPercent(window.remainingPercent))}% left`,
        });
      }
    } else if (quota.plan) {
      out.push({
        provider: name,
        plan: quota.plan,
        kind: 'tier',
        label: quota.plan,
        remaining: 100,
        resetsAt: 0,
        state: '',
        valueLabel: quota.plan,
      });
    }
  }
  return out;
}

export function shortQuotaLabel(label) {
  const key = String(label || '').trim();
  // Probe labels are "Group · Window"; the window part is what distinguishes
  // sibling meters, so shorten the tail rather than the shared group prefix.
  const tail = key.includes('·') ? key.slice(key.lastIndexOf('·') + 1).trim() : key;
  const lower = tail.toLowerCase();
  if (lower === 'rolling') return 'R';
  if (lower === '5-hour' || lower === '5h') return '5H';
  if (lower === 'weekly') return 'W';
  if (lower === 'monthly') return 'M';
  if (lower.startsWith('window ')) return 'Q';
  return (tail || 'Q').slice(0, 2).toUpperCase();
}

export function formatResetCountdown(resetsAt, nowMs = Date.now()) {
  const target = Number(resetsAt) || 0;
  if (target <= 0) return '';
  const diff = target - Number(nowMs);
  if (!Number.isFinite(diff) || diff <= 0) return 'resets now';
  const minutes = Math.floor(diff / 60000);
  if (minutes < 1) return 'resets in <1m';
  const days = Math.floor(minutes / 1440);
  const hours = Math.floor((minutes % 1440) / 60);
  const mins = minutes % 60;
  if (days > 0) return hours > 0 ? `resets in ${days}d ${hours}h` : `resets in ${days}d`;
  if (hours > 0) return mins > 0 ? `resets in ${hours}h ${mins}m` : `resets in ${hours}h`;
  return `resets in ${mins}m`;
}

export function quotaMeterTitle(entry) {
  const plan = entry.plan || providerLabel(entry.provider) || 'Subscription';
  if (entry.kind === 'tier') return `${plan} · click for usage`;
  const pct = Math.round(clampPercent(entry.remaining));
  const label = String(entry.label || '').trim().toLowerCase();
  const windowLabel = label && !label.includes('quota') ? `${label} quota` : 'quota';
  /* Spell out that the percent is remaining (e.g. "Google AI Pro: 4% of
     weekly quota remaining, resets in 3d"), never a bare ambiguous "4%". */
  const parts = [`${plan}: ${pct}% of ${windowLabel} remaining`];
  const reset = formatResetCountdown(entry.resetsAt);
  if (reset) parts.push(reset);
  parts.push('click for usage');
  return parts.join(' · ');
}

export function sumUsageBuckets(buckets) {
  const total = {
    turns: 0,
    inputTokens: 0,
    outputTokens: 0,
    cachedReadTokens: 0,
    cachedWriteTokens: 0,
    thoughtTokens: 0,
    totalTokens: 0,
    costUsd: 0,
  };
  for (const bucket of buckets) {
    if (!bucket) continue;
    total.turns += Number(bucket.turns) || 0;
    total.inputTokens += Number(bucket.inputTokens) || 0;
    total.outputTokens += Number(bucket.outputTokens) || 0;
    total.cachedReadTokens += Number(bucket.cachedReadTokens) || 0;
    total.cachedWriteTokens += Number(bucket.cachedWriteTokens) || 0;
    total.thoughtTokens += Number(bucket.thoughtTokens) || 0;
    total.totalTokens += bucketTotal(bucket);
    total.costUsd += Number(bucket.costUsd) || 0;
  }
  return total;
}

export function combinedUsage(windowKey = 'today') {
  const summary = state.usageSummary;
  if (!summary) return null;
  return sumUsageBuckets(PROVIDER_ORDER.map((name) => summary.providers?.[name]?.[windowKey]));
}
