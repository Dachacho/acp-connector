import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp } from './harness.mjs';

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

test('quotaMeterEntries shows live windows and falls back to a tier pill', () => {
  const app = loadApp();
  const summary = app.normalizeUsageSummary({
    providers: {
      opencode: {
        quota: {
          provider: 'opencode',
          plan: 'OpenCode Go',
          source: 'live',
          windows: [
            { label: 'Rolling', remainingPercent: 75, resetsAt: Date.now() + 60 * 60 * 1000 },
            { label: 'Weekly', remainingPercent: 5 },
          ],
        },
      },
      acp: {
        quota: { provider: 'acp', plan: 'Google AI Pro', source: 'tier' },
      },
    },
  });

  const entries = app.quotaMeterEntries(summary);
  assert.equal(entries.length, 3);
  assert.equal(
    JSON.stringify(entries.map((entry) => [entry.kind, entry.label, entry.state])),
    JSON.stringify([
      ['tier', 'Google AI Pro', ''],
      ['window', 'Rolling', ''],
      ['window', 'Weekly', 'danger'],
    ]),
  );
  assert.equal(app.shortQuotaLabel('Rolling'), 'R');
  assert.equal(app.shortQuotaLabel('Weekly'), 'W');
  assert.equal(app.shortQuotaLabel('Monthly'), 'M');
  assert.equal(app.shortQuotaLabel('Antigravity · 5-hour'), '5H');
  assert.equal(app.shortQuotaLabel('Antigravity · Weekly'), 'W');
  assert.equal(app.shortQuotaLabel('OpenCode Go'), 'OP');
  assert.match(app.quotaMeterTitle(entries[1]), /OpenCode Go: 75% of rolling quota remaining/);
  assert.match(app.quotaMeterTitle(entries[1]), /resets in \d/);
  assert.equal(entries[1].valueLabel, '75% left');
  assert.equal(entries[0].valueLabel, 'Google AI Pro');
});

test('quotaMeterValue says "% left" (remaining), never a bare ambiguous percent', () => {
  const app = loadApp();

  assert.equal(app.quotaMeterValue({ kind: 'window', remaining: 4 }), '4% left');
  assert.equal(app.quotaMeterValue({ kind: 'window', remaining: 75 }), '75% left');
  assert.equal(app.quotaMeterValue({ kind: 'window', remaining: 0 }), '0% left');
  assert.equal(app.quotaMeterValue({ kind: 'window', remaining: 140 }), '100% left');
  assert.equal(app.quotaMeterValue({ kind: 'tier', plan: 'Google AI Pro' }), 'Google AI Pro');
  assert.equal(app.quotaMeterValue(null), '');
});

test('quotaMeterTitle spells out remaining quota and the reset when known', () => {
  const app = loadApp();
  const entry = {
    provider: 'acp',
    plan: 'Google AI Pro',
    kind: 'window',
    label: 'Weekly',
    remaining: 4,
    resetsAt: Date.now() + 3 * 24 * 60 * 60 * 1000,
  };

  const title = app.quotaMeterTitle(entry);
  assert.match(title, /Google AI Pro: 4% of weekly quota remaining/);
  assert.match(title, /resets in 2d|resets in 3d/);
  /* No reset info: no invented countdown. */
  assert.doesNotMatch(app.quotaMeterTitle({ ...entry, resetsAt: 0 }), /resets/);
  /* Without a plan the backend name (not a model vendor) is used. */
  assert.match(app.quotaMeterTitle({ ...entry, plan: '', resetsAt: 0 }), /^Antigravity: 4% of weekly quota remaining/);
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

test('selectPrimaryQuotaMeters caps topbar meters to 2 distinct lowest-remaining windows', () => {
  const app = loadApp();
  const picked = app.selectPrimaryQuotaMeters([
    { kind: 'window', label: 'Gemini · 5-hour', remaining: 90 },
    { kind: 'window', label: 'Claude · 5-hour', remaining: 40 },
    { kind: 'window', label: 'Gemini · Weekly', remaining: 80 },
    { kind: 'window', label: 'Claude · Weekly', remaining: 15 },
    { kind: 'window', label: 'OpenCode · Monthly', remaining: 95 },
  ]);
  assert.equal(picked.length, 2);
  assert.equal(picked[0].label, 'Claude · Weekly');
  assert.equal(picked[1].label, 'Claude · 5-hour');
});

test('renderQuotaMeters builds one quiet footer line per provider', () => {
  const app = loadApp();
  app.dom.sidebarFoot = app.document.createElement('div');
  app.state.usageSummary = app.normalizeUsageSummary({
    providers: {
      opencode: {
        quota: { provider: 'opencode', source: 'live', windows: [{ label: 'Rolling', remainingPercent: 75 }] },
      },
      acp: {
        quota: { provider: 'acp', plan: 'Google AI Pro', source: 'tier' },
      },
    },
  });

  app.renderQuotaMeters();

  assert.equal(app.dom.sidebarFoot.hidden, false);
  const items = app.dom.sidebarFoot.querySelectorAll('.usage-item');
  assert.equal(items.length, 2);
  assert.equal(items[0].querySelector('.usage-name').textContent, 'OpenCode');
  assert.equal(items[0].querySelector('.usage-val').textContent, '75% left');
  assert.equal(items[1].querySelector('.usage-name').textContent, 'ACP');
  assert.equal(items[1].querySelector('.usage-val').textContent, 'Google AI Pro');
  /* Crisp muted text only: the old leading status dots are gone. */
  assert.equal(app.dom.sidebarFoot.querySelector('.usage-dot'), null);
  assert.equal(app.dom.sidebarFoot.querySelector('.usage-sep'), null);
  assert.equal(app.dom.sidebarFoot.querySelector('.quota-chip'), null);
  delete app.dom.sidebarFoot;
});

test('normalizeProjects and threadGroups deduplicate paths case-insensitively', () => {
  const app = loadApp();
  const projects = app.normalizeProjects([
    { path: '/users/mr.mgeli/desktop/acp-connector', name: 'acp-connector', recent: true },
    { path: '/Users/mr.mgeli/Desktop/acp-connector', name: 'acp-connector', isGit: true },
  ]);
  assert.equal(projects.length, 1);
  assert.equal(projects[0].path, '/Users/mr.mgeli/Desktop/acp-connector');
  assert.equal(projects[0].recent, true);
  assert.equal(projects[0].isGit, true);

  app.state.projects = projects;
  const groups = app.threadGroups([
    { id: 't1', cwd: '/users/mr.mgeli/desktop/acp-connector', title: 'A' },
    { id: 't2', cwd: '/Users/mr.mgeli/Desktop/acp-connector', title: 'B' },
  ]);
  assert.equal(groups.length, 1);
  assert.equal(groups[0][0], 'acp-connector');
  assert.equal(groups[0][1].length, 2);
});

test('usage table compares the supplied provider totals across periods', () => {
  const app = loadApp();
  const summary = app.normalizeUsageSummary({ providers: {
    codex: { today: { totalTokens: 7, turns: 1 } },
    acp: { today: { totalTokens: 12, turns: 1 }, week: { totalTokens: 50 } },
    opencode: { today: { totalTokens: 8, turns: 2 }, allTime: { totalTokens: 990, costUsd: 2.5 } },
  } });
  const table = app.buildUsageOverviewSection(summary);
  const values = (part) => Array.from(table.querySelector(part).querySelectorAll('td'), cell => cell.textContent);
  assert.deepEqual(values('tbody'), ['12', '50', '0', '8', '0', '990', '7', '0', '0']);
  assert.deepEqual(values('tfoot'), ['27', '50', '990', '4', '0', '0', '—', '—', '$2.50']);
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
