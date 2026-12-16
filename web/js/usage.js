/* acp-connector web UI — usage module. Native ES module, zero build step. */
import { PROVIDER_ORDER, bucketTotal, clampPercent } from './state.js';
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
      /* Only providers the daemon reported get a usage row. */
      present: Object.hasOwn(src, name),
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

// A window whose reset time has passed has rolled over since the snapshot was
// taken: show it as fresh rather than repeating stale usage. Usage elsewhere
// (another device, the vendor's web app) is unknown until the next fetch.
export function effectiveQuotaWindow(window, nowMs = Date.now()) {
  if (!window || !window.resetsAt || window.resetsAt > nowMs) return window;
  return { ...window, usedPercent: 0, remainingPercent: 100, limited: false, resetsAt: 0, rolledOver: true };
}

// Snapshots older than this get an "as of" label so saved numbers never read as live.
export const QUOTA_STALE_MS = 10 * 60 * 1000;

export function formatQuotaAge(fetchedAt, nowMs = Date.now()) {
  const at = Number(fetchedAt) || 0;
  if (at <= 0) return '';
  const diff = Number(nowMs) - at;
  if (!Number.isFinite(diff) || diff < QUOTA_STALE_MS) return '';
  const minutes = Math.floor(diff / 60000);
  if (minutes < 60) return `as of ${minutes}m ago`;
  const hours = Math.floor(minutes / 60);
  if (hours < 24) return `as of ${hours}h ago`;
  return `as of ${Math.floor(hours / 24)}d ago`;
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

// A provider can have separate limits for different model groups and periods.
export function usageWarning(summary, now = Date.now()) {
  let lowest = null;
  for (const name of PROVIDER_ORDER) {
    for (const window of summary?.providers?.[name]?.quota?.windows || []) {
      if (!window) continue;
      if (window.resetsAt && window.resetsAt <= now) continue;
      const remaining = window.limited ? 0 : window.remainingPercent;
      if (remaining < 20 && (!lowest || remaining < lowest.remaining)) {
        lowest = { name, window, remaining };
      }
    }
  }
  return lowest;
}
