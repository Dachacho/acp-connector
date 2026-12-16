import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp } from './harness.mjs';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import path from 'node:path';

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..', '..');

const NOW = Date.UTC(2026, 11, 12, 10, 0, 0);

test('normalizeQuotaWindow derives and clamps percentages', () => {
  const app = loadApp();

  const fromUsed = app.normalizeQuotaWindow({
    label: 'Rolling',
    usedPercent: 25,
    resetsAt: 1797085000000,
  });
  assert.equal(fromUsed.label, 'Rolling');
  assert.equal(fromUsed.usedPercent, 25);
  assert.equal(fromUsed.remainingPercent, 75);
  assert.equal(fromUsed.resetsAt, 1797085000000);

  const fromRemaining = app.normalizeQuotaWindow({ name: 'Weekly', remainingPercent: 88 });
  assert.equal(fromRemaining.label, 'Weekly');
  assert.equal(fromRemaining.usedPercent, 12);
  assert.equal(fromRemaining.remainingPercent, 88);

  const clamped = app.normalizeQuotaWindow({ usedPercent: 140, remainingPercent: -10 });
  assert.equal(clamped.usedPercent, 100);
  assert.equal(clamped.remainingPercent, 0);
  assert.equal(clamped.limited, false);

  assert.equal(app.normalizeQuotaWindow(null), null);
});

test('normalizeUsageSummary keeps provider quota and drops empty snapshots', () => {
  const app = loadApp();
  const summary = app.normalizeUsageSummary({
    providers: {
      opencode: {
        quota: {
          provider: 'opencode',
          plan: 'OpenCode Go',
          source: 'live',
          usageUrl: 'https://console.test/usage',
          windows: [{ label: 'Rolling', usedPercent: 25 }],
          budgets: [{ id: 'bud_1', limitUsd: 50, spentUsd: 12.5 }],
          fetchedAt: 123,
        },
        today: { totalTokens: 10 },
      },
      acp: {
        quota: { source: 'tier' },
      },
    },
  });

  const quota = summary.providers.opencode.quota;
  assert.ok(quota);
  assert.equal(quota.plan, 'OpenCode Go');
  assert.equal(quota.source, 'live');
  assert.equal(quota.usageUrl, 'https://console.test/usage');
  assert.equal(quota.windows.length, 1);
  assert.equal(quota.windows[0].remainingPercent, 75);
  assert.equal(quota.budgets[0].limitUsd, 50);
  assert.equal(quota.budgets[0].spentUsd, 12.5);
  assert.equal(quota.fetchedAt, 123);

  assert.equal(summary.providers.acp.quota, null);
  assert.equal(summary.providers.opencode.today.totalTokens, 10);
  assert.equal(summary.limits, undefined);
});

test('quotaMeterState applies warning and danger thresholds', () => {
  const app = loadApp();

  assert.equal(app.quotaMeterState(null), '');
  assert.equal(app.quotaMeterState({ remainingPercent: 21 }), '');
  assert.equal(app.quotaMeterState({ remainingPercent: 20 }), 'warn');
  assert.equal(app.quotaMeterState({ remainingPercent: 12 }), 'warn');
  assert.equal(app.quotaMeterState({ remainingPercent: 5 }), 'danger');
  assert.equal(app.quotaMeterState({ remainingPercent: 0 }), 'danger');
  assert.equal(app.quotaMeterState({ remainingPercent: 80, limited: true }), 'danger');
});

test('formatResetCountdown renders relative reset windows', () => {
  const app = loadApp();

  assert.equal(app.formatResetCountdown(0, NOW), '');
  assert.equal(app.formatResetCountdown(NOW + 30 * 1000, NOW), 'resets in <1m');
  assert.equal(app.formatResetCountdown(NOW + 59 * 60 * 1000, NOW), 'resets in 59m');
  assert.equal(app.formatResetCountdown(NOW + (2 * 60 + 14) * 60 * 1000, NOW), 'resets in 2h 14m');
  assert.equal(app.formatResetCountdown(NOW + 2 * 60 * 60 * 1000, NOW), 'resets in 2h');
  assert.equal(app.formatResetCountdown(NOW + (3 * 1440 + 4 * 60) * 60 * 1000, NOW), 'resets in 3d 4h');
  assert.equal(app.formatResetCountdown(NOW - 1000, NOW), 'resets now');
});

test('buildUsageQuotaBlock renders windows, budgets, and a safe link', () => {
  const app = loadApp();
  const block = app.buildUsageQuotaBlock({
    plan: 'OpenCode Go',
    source: 'live',
    usageUrl: 'https://console.test/usage',
    windows: [{ label: 'Rolling', remainingPercent: 75, resetsAt: Date.now() + 60 * 60 * 1000 }],
    budgets: [{ id: 'bud_1', limitUsd: 50, spentUsd: 12.5 }],
  });
  const text = block.textContent;
  assert.match(text, /Subscription quota/);
  assert.match(text, /OpenCode Go/);
  assert.match(text, /Rolling/);
  assert.match(text, /75% remaining/);
  assert.match(text, /resets in/);
  assert.match(text, /Budget bud_1/);
  assert.match(text, /\$12\.50 \/ \$50\.00/);
  assert.match(text, /Open usage console/);
  const link = block.querySelectorAll('a')[0];
  assert.equal(link.target, '_blank');
  assert.equal(link.rel, 'noopener noreferrer');
  assert.equal(link.href, 'https://console.test/usage');
});

test('safeHttpUrl only allows http(s) links', () => {
  const app = loadApp();
  assert.equal(app.safeHttpUrl('https://console.test/usage'), 'https://console.test/usage');
  assert.equal(app.safeHttpUrl('http://127.0.0.1:4096'), 'http://127.0.0.1:4096');
  assert.equal(app.safeHttpUrl('javascript:alert(1)'), '');
  assert.equal(app.safeHttpUrl('data:text/html,boom'), '');
  assert.equal(app.safeHttpUrl(''), '');
});

test('normalizeProjects deduplicates paths case-insensitively', () => {
  const app = loadApp();
  const projects = app.normalizeProjects([
    { path: '/users/mr.mgeli/desktop/acp-connector', name: 'acp-connector', recent: true },
    { path: '/Users/mr.mgeli/Desktop/acp-connector', name: 'acp-connector', isGit: true },
  ]);
  assert.equal(projects.length, 1);
  assert.equal(projects[0].path, '/Users/mr.mgeli/Desktop/acp-connector');
  assert.equal(projects[0].recent, true);
  assert.equal(projects[0].isGit, true);
});

test('usage table compares the supplied provider totals across periods', () => {
  const app = loadApp();
  const summary = app.normalizeUsageSummary({ providers: {
    codex: { today: { totalTokens: 7, turns: 1 } },
    acp: { today: { totalTokens: 12, turns: 1 }, week: { totalTokens: 50 } },
    opencode: { today: { totalTokens: 8, turns: 2 }, allTime: { totalTokens: 990, costUsd: 2.5 } },
  } });
  const table = app.buildUsageOverviewSection(summary);
  const values = (part) => Array.from(table.querySelector(part).querySelectorAll('td')).filter(cell => !cell.parentNode.hidden).map(cell => cell.textContent);
  assert.deepEqual(values('tbody'), ['12', '50', '0', '8', '0', '990', '7', '0', '0']);
  assert.deepEqual(values('tfoot'), ['27', '50', '990', '4', '0', '0']);
  assert.doesNotMatch(table.textContent, /Cost|\$/);
});

test('usage overview omits per-turn cost while quota budgets keep provider-reported dollars', () => {
  const app = loadApp();
  const summary = app.normalizeUsageSummary({ providers: {
    acp: { today: { totalTokens: 1200, turns: 3, inputTokens: 900, outputTokens: 300, costUsd: 9.99 } },
    opencode: {
      quota: { plan: 'OpenCode Go', budgets: [{ id: 'bud_1', limitUsd: 50, spentUsd: 12.5 }] },
    },
  } });
  const table = app.buildUsageOverviewSection(summary);
  table.querySelector('button').dispatch('click');
  const expanded = Array.from(table.querySelectorAll('.usage-detail')).filter(row => !row.hidden);
  assert.ok(expanded.length > 0);
  assert.doesNotMatch(table.textContent, /Cost|\$/);
  for (const cell of table.querySelectorAll('td')) {
    assert.doesNotMatch(cell.title || '', /\$/);
  }

  const quotas = app.buildUsageQuotasSection(summary);
  assert.match(quotas.textContent, /\$12\.50 \/ \$50\.00/);
});

test('claude plan and limits render once in the Limits section', () => {
  const app = loadApp();
  const summary = app.normalizeUsageSummary({ providers: {
    claude: {
      tier: { name: 'Claude Pro' },
      quota: {
        provider: 'claude',
        plan: 'Claude Pro',
        source: 'live',
        usageUrl: 'https://claude.ai/settings/usage',
        windows: [
          { label: '5-hour limit', usedPercent: 18.9, remainingPercent: 81.1 },
          { label: 'Weekly limit', usedPercent: 2.5, remainingPercent: 97.5 },
        ],
      },
    },
  } });
  const quotas = app.buildUsageQuotasSection(summary);
  assert.ok(quotas);
  assert.match(quotas.textContent, /5-hour limit/);
  assert.match(quotas.textContent, /Weekly limit/);
  assert.match(quotas.textContent, /81% remaining/);
  assert.equal((quotas.textContent.match(/Claude Pro/g) || []).length, 1);
  assert.equal(quotas.querySelectorAll('.usage-quota-window').length, 2);
});

test('usage sections name the provider once and preserve tier-only plans', () => {
  const app = loadApp();
  const summary = app.normalizeUsageSummary({ providers: {
    acp: { tier: { name: 'Google AI Pro' } },
    opencode: { quota: { plan: 'OpenCode', windows: [{ label: 'Weekly', remainingPercent: 4 }] } },
  } });
  const quotas = app.buildUsageQuotasSection(summary);
  assert.equal(quotas.textContent, 'AntigravityGoogle AI ProOpenCodeWeekly4% remaining');
  assert.equal(quotas.querySelector('.usage-fill').style.width, '4%');
  assert.equal(app.buildUsageQuotasSection(app.normalizeUsageSummary({})), null);
});

test('sidebar shows a plain Usage button that opens the full drawer', () => {
  const html = readFileSync(path.join(ROOT, 'web/index.html'), 'utf8');
  assert.match(html, /<div class="sidebar-foot" id="sidebarFoot">/);
  assert.match(html, /class="usage-btn" id="usageBtn"[^>]*aria-controls="usageDrawer"/);
  assert.match(html, /<span class="usage-btn-label">Usage<\/span>/);
  /* No per-provider percent bars or labels in the sidebar markup. */
  assert.doesNotMatch(html, /sidebar-foot[^]*?usage-track/);
});

test('sidebar warns only for the tightest active window below 20%', () => {
  const app = loadApp();
  const summary = app.normalizeUsageSummary({ providers: {
    acp: { quota: { windows: [{ remainingPercent: 20 }, { remainingPercent: 2, resetsAt: NOW }] } },
    codex: { quota: { windows: [{ remainingPercent: 14 }, { remainingPercent: 6 }] } },
  } });
  assert.equal(app.usageWarning(summary, NOW).remaining, 6);
  summary.providers.codex.quota.windows = [];
  assert.equal(app.usageWarning(summary, NOW), null);
  summary.providers.codex.quota.windows.push({ limited: true, remainingPercent: 50 });
  assert.equal(app.usageWarning(summary, NOW).remaining, 0);
  assert.equal(app.usageWarning(null), null);
  assert.equal(app.usageWarning({}), null);
});

test('provider details expand independently and survive a refresh', () => {
  const app = loadApp();
  const summary = app.normalizeUsageSummary({ providers: {
    acp: { today: { inputTokens: 31, cachedReadTokens: 21, thoughtTokens: 5 } },
  } });
  const table = app.buildUsageOverviewSection(summary);
  const toggle = table.querySelector('button');
  assert.equal(toggle.getAttribute('aria-expanded'), 'false');
  toggle.dispatch('click');
  const visible = node => node.querySelectorAll('.usage-detail').filter(row => !row.hidden);
  assert.equal(visible(table).length, 5);
  const refreshed = app.buildUsageOverviewSection(summary);
  assert.match(visible(refreshed)[2].textContent, /Cache read21/);
  refreshed.querySelector('button').dispatch('click');
  assert.equal(visible(refreshed).length, 0);
});

test('usage requests share work and update only the sidebar while closed', async () => {
  const app = loadApp();
  const { dom } = app;
  for (const id of ['usageDrawer', 'usageBody', 'usageWarning', 'usageUpdated', 'refreshUsageBtn']) dom[id] = app.el('div');
  dom.usageDrawer.hidden = true;
  dom.usageDrawer.setAttribute('aria-hidden', 'true');
  let count = 0;
  app.setFetch(async () => {
    count++;
    return new Response(JSON.stringify({ providers: { codex: {
      quota: { windows: [{ label: 'Weekly', remainingPercent: 12 }] },
      today: { totalTokens: 128000, turns: 24, costUsd: 1.82 },
    } } }));
  });
  await Promise.all([app.loadUsage(), app.loadUsage()]);
  assert.equal(count, 1);
  assert.equal(dom.usageWarning.textContent, 'Codex 12% left');
  assert.equal(dom.usageBody.children.length, 0);
  dom.usageDrawer.hidden = false;
  dom.usageDrawer.setAttribute('aria-hidden', 'false');
  await app.loadUsage();
  assert.equal(dom.usageBody.querySelector('.usage-today').textContent, 'Today128kTokens24Turns');
  assert.doesNotMatch(dom.usageBody.textContent, /Cost|\$/);
  app.setFetch(async () => { throw new Error('offline'); });
  await app.loadUsage();
  assert.match(dom.usageUpdated.textContent, /Refresh failed/);
  assert.ok(dom.usageBody.querySelector('.usage-today'));
});

test('effectiveQuotaWindow treats a passed reset as a fresh window', () => {
  const app = loadApp();
  const live = { label: '5-hour limit', usedPercent: 90, remainingPercent: 10, limited: false, resetsAt: NOW + 60_000 };
  assert.equal(app.effectiveQuotaWindow(live, NOW), live);
  const spent = { label: '5-hour limit', usedPercent: 100, remainingPercent: 0, limited: true, resetsAt: NOW - 60_000 };
  const fresh = app.effectiveQuotaWindow(spent, NOW);
  assert.equal(fresh.remainingPercent, 100);
  assert.equal(fresh.limited, false);
  assert.equal(fresh.rolledOver, true);
  assert.equal(spent.limited, true, 'original window is not mutated');
  const noReset = { label: 'Monthly', remainingPercent: 40, resetsAt: 0 };
  assert.equal(app.effectiveQuotaWindow(noReset, NOW), noReset);
});

test('formatQuotaAge labels only snapshots older than ten minutes', () => {
  const app = loadApp();
  assert.equal(app.formatQuotaAge(0, NOW), '');
  assert.equal(app.formatQuotaAge(NOW - 5 * 60_000, NOW), '');
  assert.equal(app.formatQuotaAge(NOW - 12 * 60_000, NOW), 'as of 12m ago');
  assert.equal(app.formatQuotaAge(NOW - 3 * 3_600_000, NOW), 'as of 3h ago');
  assert.equal(app.formatQuotaAge(NOW - 2 * 86_400_000, NOW), 'as of 2d ago');
});

test('saved quota shows its age and passed windows as reset', () => {
  const app = loadApp();
  const now = Date.now();
  const block = app.buildUsageQuotaBlock({
    plan: 'Claude Pro',
    source: 'live',
    fetchedAt: now - 3 * 3_600_000,
    windows: [
      { label: '5-hour limit', usedPercent: 100, remainingPercent: 0, limited: true, resetsAt: now - 60_000 },
      { label: 'Weekly limit', usedPercent: 40, remainingPercent: 60, resetsAt: now + 86_400_000 },
    ],
  }, 'claude');
  const text = block.textContent;
  assert.match(text, /as of 3h ago/);
  assert.doesNotMatch(text, /limit reached/);
  assert.match(text, /reset since last check/);
  assert.match(text, /100% remaining/);
  assert.match(text, /60% remaining/);
  assert.equal(block.querySelectorAll('.usage-quota-window.is-rolled-over').length, 1);
});

test('fresh quota has no age label', () => {
  const app = loadApp();
  const block = app.buildUsageQuotaBlock({
    plan: 'Claude Pro', source: 'live', fetchedAt: Date.now() - 60_000,
    windows: [{ label: '5-hour limit', remainingPercent: 80, resetsAt: Date.now() + 3_600_000 }],
  }, 'claude');
  assert.doesNotMatch(block.textContent, /as of/);
  assert.equal(block.querySelector('.usage-quota-age').hidden, true);
});
